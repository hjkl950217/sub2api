package service

// FORK: /v1/responses 的 legacy messages 入口对 Anthropic 风格内容块的识别与改写（二开新增文件）。
// FORK-ANCHOR: legacy-messages-anthropic-blocks（二开：/v1/responses 的 legacy
// messages 入口识别 Anthropic 风格的 tool_use / tool_result / image 内容块，
// 改写成 Chat 等价形态后再由 ChatCompletionsToResponses 转成 Responses 的
// function_call / function_call_output / input_image 项。）
//
// 背景：convertLegacyResponsesMessages 把 legacy messages 当 Chat Completions
// 请求解析。ChatContentPart 只认识 text / image_url / file / input_audio，解析
// 时 Anthropic 块里的字段全部丢失，转换阶段再按未知类型静默跳过，历史里的工具
// 调用、工具结果和图片就一起消失。这里先把块改写成 Chat 能表达的形态：
//   - assistant 的 tool_use → 消息的 tool_calls[]（之后变成 function_call）
//   - user 的 tool_result → 独立的 role=tool 消息（之后变成 function_call_output）
//   - image（source 形态）→ image_url 分片（之后变成 input_image）
//   - document → file 分片或文本（之后变成 input_file / input_text）
//   - search_result → 文本分片
//   - tool_result 的 is_error → 结果文本前加 "Error: " 前缀
//
// 无法解析的 image / document 块改写成文本占位，不再被静默丢弃。

import (
	"bytes"
	"encoding/base64"
	"strings"
)

const (
	legacyResponsesImageInvalidBase64Placeholder    = "[image omitted: invalid base64 data]"
	legacyResponsesImageUnsupportedPlaceholder      = "[image omitted: unsupported image source]"
	legacyResponsesDocumentInvalidBase64Placeholder = "[document omitted: invalid base64 data]"
	legacyResponsesDocumentUnsupportedPlaceholder   = "[document omitted: unsupported document source]"
)

// rewriteLegacyResponsesMessageBlocks 改写 legacy messages 数组里的 Anthropic
// 风格内容块。没有可改写的块时原样返回并返回 false。
func rewriteLegacyResponsesMessageBlocks(messages []any) ([]any, bool) {
	rewritten := make([]any, 0, len(messages))
	changed := false
	for _, rawMessage := range messages {
		message, ok := rawMessage.(map[string]any)
		if !ok {
			rewritten = append(rewritten, rawMessage)
			continue
		}
		items, messageChanged := rewriteLegacyResponsesMessage(message)
		if !messageChanged {
			rewritten = append(rewritten, message)
			continue
		}
		changed = true
		rewritten = append(rewritten, items...)
	}
	if !changed {
		return messages, false
	}
	return rewritten, true
}

// rewriteLegacyResponsesMessage 处理单条消息。一条消息里的 tool_result 块会拆成
// 若干独立的 role=tool 消息放在原消息前面；剩余内容仍作为原角色的消息保留，内容
// 为空且没有 tool_calls 时不再输出这条空消息。
// FORK-ANCHOR: legacy-messages-role-boundary-blocks（二开：非 assistant 消息里的
// tool_use 拆成独立的 assistant tool_calls 消息，assistant 消息里的 image/document
// 拆成随后的 user 媒体消息，避免跨角色边界时被静默丢弃）
func rewriteLegacyResponsesMessage(message map[string]any) ([]any, bool) {
	blocks, ok := message["content"].([]any)
	if !ok || len(blocks) == 0 {
		return []any{message}, false
	}
	role, _ := message["role"].(string)
	isAssistant := role == "assistant"

	var toolMessages []any
	var remaining []any
	var mediaParts []any
	var toolCalls []any
	changed := false

	for _, rawBlock := range blocks {
		block, ok := rawBlock.(map[string]any)
		if !ok {
			remaining = append(remaining, rawBlock)
			continue
		}
		blockType, _ := block["type"].(string)
		switch blockType {
		case "image":
			part := legacyResponsesAnthropicImagePart(block)
			if isAssistant {
				mediaParts = append(mediaParts, part)
			} else {
				remaining = append(remaining, part)
			}
			changed = true
		case "document":
			part := legacyResponsesAnthropicDocumentPart(block)
			if isAssistant {
				mediaParts = append(mediaParts, part)
			} else {
				remaining = append(remaining, part)
			}
			changed = true
		case "search_result":
			if part, ok := legacyResponsesAnthropicSearchResultPart(block); ok {
				remaining = append(remaining, part)
				changed = true
				continue
			}
			remaining = append(remaining, rawBlock)
		case "tool_use":
			toolCalls = append(toolCalls, legacyResponsesAnthropicToolCall(block))
			changed = true
		case "tool_result":
			toolMessages = append(toolMessages, legacyResponsesAnthropicToolResultMessage(block))
			changed = true
		default:
			remaining = append(remaining, rawBlock)
		}
	}
	if !changed {
		return []any{message}, false
	}

	existingToolCalls, _ := message["tool_calls"].([]any)
	messageToolCalls := toolCalls
	var orphanToolCalls []any
	if !isAssistant {
		orphanToolCalls = toolCalls
		messageToolCalls = nil
	}

	result := make([]any, 0, len(toolMessages)+3)
	result = append(result, toolMessages...)
	if len(remaining) > 0 || len(messageToolCalls) > 0 || len(existingToolCalls) > 0 {
		updated := make(map[string]any, len(message)+1)
		for key, value := range message {
			updated[key] = value
		}
		if len(remaining) > 0 {
			updated["content"] = remaining
		} else {
			delete(updated, "content")
		}
		if len(messageToolCalls) > 0 {
			combined := make([]any, 0, len(existingToolCalls)+len(messageToolCalls))
			combined = append(combined, existingToolCalls...)
			combined = append(combined, messageToolCalls...)
			updated["tool_calls"] = combined
		}
		result = append(result, updated)
	}
	if len(mediaParts) > 0 {
		result = append(result, map[string]any{
			"role":    "user",
			"content": mediaParts,
		})
	}
	if len(orphanToolCalls) > 0 {
		result = append(result, map[string]any{
			"role":       "assistant",
			"tool_calls": orphanToolCalls,
		})
	}
	return result, true
}

// legacyResponsesAnthropicToolCall 把 Anthropic tool_use 块转成 Chat 的
// tool_calls 条目。input 原样序列化为 arguments 字符串，空输入写 "{}"。
func legacyResponsesAnthropicToolCall(block map[string]any) map[string]any {
	arguments := "{}"
	if input, ok := block["input"]; ok && input != nil {
		if raw, err := marshalOpenAIUpstreamJSON(input); err == nil && len(bytes.TrimSpace(raw)) > 0 && string(raw) != "null" {
			arguments = string(raw)
		}
	}
	id, _ := block["id"].(string)
	name, _ := block["name"].(string)
	return map[string]any{
		"id":   id,
		"type": "function",
		"function": map[string]any{
			"name":      name,
			"arguments": arguments,
		},
	}
}

// legacyResponsesAnthropicToolResultMessage 把 Anthropic tool_result 块转成
// Chat 的 role=tool 消息。缺少 tool_use_id 时不写 tool_call_id，交给
// convertChatMessagesToResponsesInput 按调用顺序配对。
func legacyResponsesAnthropicToolResultMessage(block map[string]any) map[string]any {
	isError, _ := block["is_error"].(bool)
	message := map[string]any{
		"role":    "tool",
		"content": legacyResponsesAnthropicToolResultContent(block["content"], isError),
	}
	if toolUseID, _ := block["tool_use_id"].(string); strings.TrimSpace(toolUseID) != "" {
		message["tool_call_id"] = toolUseID
	}
	return message
}

// legacyResponsesAnthropicToolResultContent 把 tool_result 的 content（字符串或
// 内容块数组）转成 Chat 能解析的形态：text 保持原样，image 转成 image_url 分片，
// document 转成 file 分片或文本，search_result 转成文本；is_error 时在文本前加
// "Error: " 前缀，与 Anthropic→Responses 的既有约定一致。
func legacyResponsesAnthropicToolResultContent(raw any, isError bool) any {
	switch value := raw.(type) {
	case string:
		if isError {
			if strings.TrimSpace(value) == "" {
				return "Error: (empty)"
			}
			return "Error: " + value
		}
		return value
	case []any:
		parts := make([]any, 0, len(value))
		for _, rawBlock := range value {
			block, ok := rawBlock.(map[string]any)
			if !ok {
				continue
			}
			switch blockType, _ := block["type"].(string); blockType {
			case "text":
				if text, _ := block["text"].(string); text != "" {
					parts = append(parts, map[string]any{"type": "text", "text": text})
				}
			case "image":
				parts = append(parts, legacyResponsesAnthropicImagePart(block))
			case "document":
				parts = append(parts, legacyResponsesAnthropicDocumentPart(block))
			case "search_result":
				if part, ok := legacyResponsesAnthropicSearchResultPart(block); ok {
					parts = append(parts, part)
				}
			}
		}
		if isError {
			parts = markLegacyResponsesToolResultErrorParts(parts)
		}
		if len(parts) == 0 {
			if isError {
				return "Error: (empty)"
			}
			return ""
		}
		return parts
	case nil:
		if isError {
			return "Error: (empty)"
		}
		return ""
	default:
		rawJSON, err := marshalOpenAIUpstreamJSON(value)
		if err != nil {
			if isError {
				return "Error: (empty)"
			}
			return ""
		}
		text := string(rawJSON)
		if isError {
			return "Error: " + text
		}
		return text
	}
}

// markLegacyResponsesToolResultErrorParts 给内容分片列表补上错误标记：优先给第一个
// 非空文本分片加 "Error: " 前缀，没有文本分片时在最前面补一条错误文本，图片等
// 媒体分片保持原样。
func markLegacyResponsesToolResultErrorParts(parts []any) []any {
	for _, rawPart := range parts {
		part, ok := rawPart.(map[string]any)
		if !ok {
			continue
		}
		if partType, _ := part["type"].(string); partType != "text" {
			continue
		}
		if text, _ := part["text"].(string); strings.TrimSpace(text) != "" {
			part["text"] = "Error: " + text
			return parts
		}
	}
	return append([]any{map[string]any{"type": "text", "text": "Error: (empty)"}}, parts...)
}

// legacyResponsesAnthropicImagePart 把 Anthropic image 块转成 Chat 的 image_url
// 分片；image_url 之后会被映射为 Responses 的 input_image。source 为 file 时写
// file_id 字段（Responses input_image 支持 file_id 引用）。source 不可用或
// base64 无效时返回文本占位，避免图片块被静默丢弃。
func legacyResponsesAnthropicImagePart(block map[string]any) map[string]any {
	source, ok := block["source"].(map[string]any)
	if !ok || source == nil {
		return legacyResponsesTextPart(legacyResponsesImageUnsupportedPlaceholder)
	}
	switch sourceType, _ := source["type"].(string); strings.TrimSpace(sourceType) {
	case "url":
		if url, _ := source["url"].(string); strings.TrimSpace(url) != "" {
			return legacyResponsesImageURLPart(url)
		}
	case "base64":
		data, _ := source["data"].(string)
		if !legacyResponsesValidBase64(data) {
			return legacyResponsesTextPart(legacyResponsesImageInvalidBase64Placeholder)
		}
		mediaType, _ := source["media_type"].(string)
		if strings.TrimSpace(mediaType) == "" {
			mediaType = "image/png"
		}
		return legacyResponsesImageURLPart("data:" + mediaType + ";base64," + data)
	case "file":
		if fileID, _ := source["file_id"].(string); strings.TrimSpace(fileID) != "" {
			return map[string]any{
				"type":      "image_url",
				"image_url": map[string]any{"file_id": fileID},
			}
		}
	}
	return legacyResponsesTextPart(legacyResponsesImageUnsupportedPlaceholder)
}

// legacyResponsesAnthropicDocumentPart 把 Anthropic document 块转成 Chat 分片：
// base64 / file source → file 分片（之后变成 input_file）；text / content / url
// source → text 分片。source 不可用或 base64 无效时返回文本占位。
func legacyResponsesAnthropicDocumentPart(block map[string]any) map[string]any {
	source, ok := block["source"].(map[string]any)
	if !ok || source == nil {
		return legacyResponsesTextPart(legacyResponsesDocumentUnsupportedPlaceholder)
	}
	title, _ := block["title"].(string)
	title = strings.TrimSpace(title)
	switch sourceType, _ := source["type"].(string); strings.TrimSpace(sourceType) {
	case "base64":
		data, _ := source["data"].(string)
		if !legacyResponsesValidBase64(data) {
			return legacyResponsesTextPart(legacyResponsesDocumentInvalidBase64Placeholder)
		}
		mediaType, _ := source["media_type"].(string)
		if strings.TrimSpace(mediaType) == "" {
			mediaType = "application/pdf"
		}
		file := map[string]any{"file_data": "data:" + mediaType + ";base64," + data}
		if title != "" {
			file["filename"] = title
		}
		return map[string]any{"type": "file", "file": file}
	case "file":
		fileID, _ := source["file_id"].(string)
		if strings.TrimSpace(fileID) == "" {
			return legacyResponsesTextPart(legacyResponsesDocumentUnsupportedPlaceholder)
		}
		file := map[string]any{"file_id": fileID}
		if title != "" {
			file["filename"] = title
		}
		return map[string]any{"type": "file", "file": file}
	case "text":
		if data, _ := source["data"].(string); strings.TrimSpace(data) != "" {
			return legacyResponsesTextPart(data)
		}
	case "content":
		inner, _ := source["content"].([]any)
		var texts []string
		for _, rawBlock := range inner {
			block, ok := rawBlock.(map[string]any)
			if !ok {
				continue
			}
			if innerType, _ := block["type"].(string); innerType != "text" {
				continue
			}
			if text, _ := block["text"].(string); text != "" {
				texts = append(texts, text)
			}
		}
		if len(texts) > 0 {
			return legacyResponsesTextPart(strings.Join(texts, "\n"))
		}
	case "url":
		if url, _ := source["url"].(string); strings.TrimSpace(url) != "" {
			if title != "" {
				return legacyResponsesTextPart(title + "\n" + url)
			}
			return legacyResponsesTextPart(url)
		}
	}
	return legacyResponsesTextPart(legacyResponsesDocumentUnsupportedPlaceholder)
}

// legacyResponsesAnthropicSearchResultPart 把 Anthropic search_result 块压平成一条
// 文本分片：标题、来源链接与内容文本逐行拼接。
func legacyResponsesAnthropicSearchResultPart(block map[string]any) (map[string]any, bool) {
	var parts []string
	if title, _ := block["title"].(string); strings.TrimSpace(title) != "" {
		parts = append(parts, strings.TrimSpace(title))
	}
	if source, _ := block["source"].(string); strings.TrimSpace(source) != "" {
		parts = append(parts, strings.TrimSpace(source))
	}
	var texts []string
	switch content := block["content"].(type) {
	case string:
		if strings.TrimSpace(content) != "" {
			texts = append(texts, content)
		}
	case []any:
		for _, rawBlock := range content {
			inner, ok := rawBlock.(map[string]any)
			if !ok {
				continue
			}
			if innerType, _ := inner["type"].(string); innerType != "text" {
				continue
			}
			if text, _ := inner["text"].(string); text != "" {
				texts = append(texts, text)
			}
		}
	}
	if len(texts) > 0 {
		parts = append(parts, strings.Join(texts, "\n"))
	}
	if len(parts) == 0 {
		return nil, false
	}
	return legacyResponsesTextPart(strings.Join(parts, "\n")), true
}

func legacyResponsesValidBase64(data string) bool {
	if strings.TrimSpace(data) == "" {
		return false
	}
	if _, err := base64.StdEncoding.DecodeString(data); err == nil {
		return true
	}
	_, err := base64.RawStdEncoding.DecodeString(data)
	return err == nil
}

func legacyResponsesImageURLPart(url string) map[string]any {
	return map[string]any{
		"type":      "image_url",
		"image_url": map[string]any{"url": url},
	}
}

func legacyResponsesTextPart(text string) map[string]any {
	return map[string]any{"type": "text", "text": text}
}
