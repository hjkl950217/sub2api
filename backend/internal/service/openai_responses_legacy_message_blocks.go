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
		case "input_text", "output_text":
			// FORK-ANCHOR: legacy-messages-native-text-part（二开：Responses 原生 input_text/output_text
			// 分片还原为 Chat text 分片，不再被 JSON 包装降级）
			text, _ := block["text"].(string)
			remaining = append(remaining, map[string]any{"type": "text", "text": text})
			changed = true
		case "tool_use":
			toolCalls = append(toolCalls, legacyResponsesAnthropicToolCall(block))
			changed = true
		case "tool_result":
			toolMessages = append(toolMessages, legacyResponsesAnthropicToolResultMessage(block))
			changed = true
		case "thinking", "redacted_thinking", "server_tool_use", "web_search_tool_result",
			"mcp_tool_use", "mcp_tool_result", "web_fetch_tool_result", "code_execution_tool_result",
			"container_upload", "tool_reference":
			// FORK-ANCHOR: legacy-messages-anthropic-block-fallback（二开：assistant 的 thinking /
			// redacted_thinking / 服务端工具块交给 ChatCompletionsToResponses 的 parseAssistantContent
			// 映射为 reasoning / web_search_call 或降级文本）
			if isAssistant {
				// assistant 的这些块交给 ChatCompletionsToResponses 的
				// parseAssistantContent 映射为 reasoning / web_search_call 或降级文本。
				remaining = append(remaining, rawBlock)
				continue
			}
			// FORK-ANCHOR: legacy-messages-anthropic-block-fallback（二开：非 assistant 消息里的
			// Anthropic 专有块在 Chat 分片里无法表达，降级为可读文本而不是整块丢失）
			remaining = append(remaining, legacyResponsesAnthropicBlockFallbackPart(block))
			changed = true
		default:
			// FORK-ANCHOR: legacy-messages-anthropic-block-fallback（二开：default 改为白名单，
			// 只放行 ChatContentPart 支持、下游能保留的分片；其余未列出的 Anthropic 块一律
			// 降级为可读文本并置 changed，避免 Chat 转换阶段按未知类型静默丢弃）
			if isLegacyChatContentPartType(blockType) {
				remaining = append(remaining, rawBlock)
				continue
			}
			remaining = append(remaining, legacyResponsesAnthropicBlockFallbackPart(block))
			changed = true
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

// FORK-ANCHOR: legacy-messages-anthropic-block-fallback（二开：判断内容块是否为 ChatContentPart
// 支持的形态，只有 text/image_url/file/input_audio 能安全透传给 Chat 转换）
// isLegacyChatContentPartType 判断内容块类型是否属于 Chat 能表达、下游能保留的分片。
// input_image / input_file 不在其中：ChatContentPart 不识别它们，透传会在 Chat 转换阶段
// 再次被静默丢弃，因此这类块要走 fallback 降级。
func isLegacyChatContentPartType(blockType string) bool {
	switch strings.TrimSpace(blockType) {
	case "text", "image_url", "file", "input_audio":
		return true
	default:
		return false
	}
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
				// FORK-ANCHOR: legacy-messages-tool-result-non-map（二开：tool_result content 数组里的
				// 非对象元素转成文本分片，不再静默跳过）
				if part, ok := legacyResponsesToolResultScalarPart(rawBlock); ok {
					parts = append(parts, part)
				}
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
			case "tool_reference":
				// FORK-ANCHOR: legacy-messages-tool-result-tool-reference（二开：tool_result 里的
				// Anthropic tool_reference 块降级为可读文本标记，不再被静默跳过）
				if part, ok := legacyResponsesAnthropicToolReferencePart(block); ok {
					parts = append(parts, part)
				}
			default:
				// FORK-ANCHOR: legacy-messages-anthropic-block-fallback（二开：tool_result 里其它
				// 无法映射的 Anthropic 内容块降级为可读文本，不再被静默跳过）
				parts = append(parts, legacyResponsesAnthropicBlockFallbackPart(block))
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
		// FORK-ANCHOR: rr-low-media-sanitize-string-payload（二开：对象形态的 tool_result
		// 载荷先走媒体降级再序列化，避免内嵌 image/base64 原样进入 function_call_output）
		rawJSON, err := marshalOpenAIUpstreamJSON(legacyResponsesSanitizeAnthropicMediaValue(value))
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

// FORK-ANCHOR: legacy-messages-media-file-id（二开：image/document 的 file source
// 以 file_id 保留，下游还原为 source.type=file）
// legacyResponsesAnthropicImagePart 把 Anthropic image 块转成 Chat 的 image_url
// 分片；image_url 之后会被映射为 Responses 的 input_image。source 为 file 时写
// file_id 字段（Responses input_image 支持 file_id 引用，下游转 Anthropic 时
// 还原为 source.type=file）。source 不可用或 base64 无效时返回文本占位，避免图片块被静默丢弃。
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

// FORK-ANCHOR: legacy-messages-anthropic-block-fallback（二开：非 assistant 消息的未知
// Anthropic 内容块降级为可读文本分片，避免 Chat 转换阶段整块丢失）
func legacyResponsesAnthropicBlockFallbackPart(block map[string]any) map[string]any {
	blockType, _ := block["type"].(string)
	blockType = strings.TrimSpace(blockType)
	switch blockType {
	case "mcp_tool_use", "server_tool_use":
		name, _ := block["name"].(string)
		name = strings.TrimSpace(name)
		if name == "" {
			name = "unknown"
		}
		args := "{}"
		if input := block["input"]; input != nil {
			if raw, err := marshalOpenAIUpstreamJSON(input); err == nil && len(bytes.TrimSpace(raw)) > 0 && string(bytes.TrimSpace(raw)) != "null" {
				args = string(bytes.TrimSpace(raw))
			}
		}
		return legacyResponsesTextPart("[" + blockType + ": " + name + " " + args + "]")
	case "mcp_tool_result", "web_fetch_tool_result", "code_execution_tool_result":
		if content, ok := block["content"]; ok && content != nil {
			if raw, err := marshalOpenAIUpstreamJSON(legacyResponsesSanitizeAnthropicMediaValue(content)); err == nil && len(bytes.TrimSpace(raw)) > 0 && string(bytes.TrimSpace(raw)) != "null" {
				return legacyResponsesTextPart("[" + blockType + ": " + string(bytes.TrimSpace(raw)) + "]")
			}
		}
	case "bash_code_execution_tool_result", "text_editor_code_execution_tool_result", "tool_search_tool_result":
		// FORK-ANCHOR: legacy-messages-anthropic-block-fallback（二开：代码执行 / 工具搜索类结果块
		// 输出含 stdout / content / tool_references 的可读文本，不再整块丢失）
		value := legacyResponsesToolResultReadableText(block["content"])
		if value == "" {
			return legacyResponsesTextPart("[" + blockType + "]")
		}
		return legacyResponsesTextPart("[" + blockType + ": " + value + "]")
	case "container_upload":
		if fileID, _ := block["file_id"].(string); strings.TrimSpace(fileID) != "" {
			return legacyResponsesTextPart("[container_upload: " + strings.TrimSpace(fileID) + "]")
		}
	case "tool_reference":
		if part, ok := legacyResponsesAnthropicToolReferencePart(block); ok {
			return part
		}
	case "redacted_thinking", "thinking":
		if text, _ := block["thinking"].(string); strings.TrimSpace(text) != "" {
			return legacyResponsesTextPart("[thinking: " + strings.TrimSpace(text) + "]")
		}
		if data, _ := block["data"].(string); strings.TrimSpace(data) != "" {
			return legacyResponsesTextPart("[redacted_thinking: " + strings.TrimSpace(data) + "]")
		}
	case "web_search_tool_result":
		if raw, err := marshalOpenAIUpstreamJSON(legacyResponsesSanitizeAnthropicMediaValue(block["content"])); err == nil && len(bytes.TrimSpace(raw)) > 0 && string(bytes.TrimSpace(raw)) != "null" {
			return legacyResponsesTextPart("[web_search_tool_result: " + string(bytes.TrimSpace(raw)) + "]")
		}
	case "image", "image_url", "input_image":
		// FORK-ANCHOR: legacy-messages-media-block-placeholder（二开：媒体分片降级为占位文本，
		// 不把 data URI / base64 载荷倒进正文；image_url/input_image 与 image 统一占位）
		return legacyResponsesTextPart("[image block]")
	case "document":
		// FORK-ANCHOR: legacy-messages-media-block-placeholder（二开：文档块占位，不倾倒载荷）
		return legacyResponsesTextPart("[document block]")
	case "file", "input_file":
		// FORK-ANCHOR: legacy-messages-media-block-placeholder（二开：文件块保留文件名占位，不倾倒载荷）
		return legacyResponsesTextPart(legacyResponsesFileBlockPlaceholder(block))
	case "input_audio":
		// FORK-ANCHOR: legacy-messages-media-block-placeholder（二开：音频块占位，不倾倒 base64）
		return legacyResponsesTextPart("[input_audio block]")
	}
	if blockType == "" {
		blockType = "unknown"
	}
	if raw, err := marshalOpenAIUpstreamJSON(legacyResponsesSanitizeAnthropicMediaValue(block)); err == nil && len(bytes.TrimSpace(raw)) > 0 &&
		string(bytes.TrimSpace(raw)) != "null" && string(bytes.TrimSpace(raw)) != "{}" {
		return legacyResponsesTextPart("[" + blockType + ": " + string(bytes.TrimSpace(raw)) + "]")
	}
	return legacyResponsesTextPart("[" + blockType + "]")
}

// FORK-ANCHOR: legacy-messages-anthropic-block-fallback（二开：从代码执行 / 工具搜索结果 content
// 提取 stdout、stderr、content 与 tool_references 的可读文本，嵌套媒体已换成占位）
func legacyResponsesToolResultReadableText(content any) string {
	if text, ok := content.(string); ok {
		return strings.TrimSpace(text)
	}
	if object, ok := content.(map[string]any); ok {
		var parts []string
		for _, key := range []string{"stdout", "stderr", "content"} {
			if value, _ := object[key].(string); strings.TrimSpace(value) != "" {
				parts = append(parts, strings.TrimSpace(value))
			}
		}
		if refs, ok := object["tool_references"].([]any); ok {
			for _, raw := range refs {
				ref, _ := raw.(map[string]any)
				if name, _ := ref["tool_name"].(string); strings.TrimSpace(name) != "" {
					parts = append(parts, "tool_reference: "+strings.TrimSpace(name))
				}
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, "; ")
		}
	}
	if raw, err := marshalOpenAIUpstreamJSON(legacyResponsesSanitizeAnthropicMediaValue(content)); err == nil {
		text := string(bytes.TrimSpace(raw))
		if text != "" && text != "null" && text != "{}" {
			return text
		}
	}
	return ""
}

// FORK-ANCHOR: legacy-messages-media-block-placeholder（二开：文件块从 Chat file.filename
// 或 Responses filename 读取文件名，输出 "[file block: <name>]" 占位）
func legacyResponsesFileBlockPlaceholder(block map[string]any) string {
	name := ""
	if file, ok := block["file"].(map[string]any); ok {
		name, _ = file["filename"].(string)
	}
	if strings.TrimSpace(name) == "" {
		name, _ = block["filename"].(string)
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return "[file block]"
	}
	return "[file block: " + name + "]"
}

// FORK-ANCHOR: legacy-messages-media-block-placeholder（二开：递归把嵌套媒体块换成占位文本，
// 避免 mcp_tool_result / web_fetch_tool_result 等的 content 把 data URI / base64 倒进正文）
func legacyResponsesSanitizeAnthropicMediaValue(value any) any {
	switch v := value.(type) {
	case map[string]any:
		if typ, _ := v["type"].(string); strings.TrimSpace(typ) != "" {
			switch strings.TrimSpace(typ) {
			case "image", "image_url", "input_image":
				return "[image block]"
			case "document":
				return "[document block]"
			case "file", "input_file":
				return legacyResponsesFileBlockPlaceholder(v)
			case "input_audio":
				return "[input_audio block]"
			}
		}
		out := make(map[string]any, len(v))
		for key, item := range v {
			out[key] = legacyResponsesSanitizeAnthropicMediaValue(item)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = legacyResponsesSanitizeAnthropicMediaValue(item)
		}
		return out
	case string:
		return legacyResponsesMediaPayloadPlaceholderText(v)
	default:
		return value
	}
}

// FORK-ANCHOR: rr-low-media-sanitize-string-payload（二开：字符串载荷的 base64 降级——
// data URI 与超长 base64 串替换为占位；与 apicompat 侧 legacySanitizeAnthropicMediaValue
// 同规则，两处必须同步改）
const (
	legacyResponsesMediaBase64PayloadMinLen = 512
	legacyResponsesMediaPayloadPlaceholder  = "[base64 payload omitted]"
)

// legacyResponsesMediaPayloadPlaceholderText 把媒体载荷字符串换成占位文本，其余原样返回。
func legacyResponsesMediaPayloadPlaceholderText(value string) string {
	trimmed := strings.TrimSpace(value)
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "data:") {
		if strings.Contains(lower, ";base64,") {
			return legacyResponsesMediaPayloadPlaceholder
		}
		return value
	}
	if len(trimmed) < legacyResponsesMediaBase64PayloadMinLen {
		return value
	}
	for _, r := range trimmed {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9':
		case r == '+', r == '/', r == '=', r == '-', r == '_', r == '\r', r == '\n':
		default:
			return value
		}
	}
	return legacyResponsesMediaPayloadPlaceholder
}

// FORK-ANCHOR: legacy-messages-tool-result-tool-reference（二开：tool_reference 降级为
// "[tool_reference: <tool_name>]" 文本，保留 ToolSearch 揭示的工具名）
func legacyResponsesAnthropicToolReferencePart(block map[string]any) (map[string]any, bool) {
	name, _ := block["tool_name"].(string)
	name = strings.TrimSpace(name)
	if name == "" {
		return legacyResponsesTextPart("[tool_reference]"), true
	}
	return legacyResponsesTextPart("[tool_reference: " + name + "]"), true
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

// FORK-ANCHOR: legacy-messages-tool-result-non-map（二开：tool_result content 数组里的
// 字符串/数字等非对象元素转成 text 分片，保留原顺序；nil 跳过避免噪声）
func legacyResponsesToolResultScalarPart(value any) (map[string]any, bool) {
	switch v := value.(type) {
	case nil:
		return nil, false
	case string:
		return legacyResponsesTextPart(v), true
	default:
		raw, err := marshalOpenAIUpstreamJSON(v)
		if err != nil {
			return nil, false
		}
		text := string(bytes.TrimSpace(raw))
		if text == "" || text == "null" {
			return nil, false
		}
		return legacyResponsesTextPart(text), true
	}
}
