package apicompat

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// This file implements a DIRECT bridge between Anthropic Messages and OpenAI
// Chat Completions, skipping the Responses API intermediate representation.
//
// The existing chat-fallback path (forwardAnthropicViaRawChatCompletions) chains
// two Responses-anchored bridges — Anthropic→Responses→ChatCompletions on the
// request side and CC→Responses→Anthropic on the response side — so every
// streaming token runs through two state machines. For force-chat accounts
// (third-party OpenAI-compatible upstreams that only speak /v1/chat/completions)
// the Responses layer is pure overhead: these upstreams never see Responses
// semantics, and the clients reaching them via /v1/messages use standard
// function tools (no custom/tool_search/namespace Codex constructs).
//
// The direct bridge collapses both directions into a single conversion each:
//
//	Request:  Anthropic Messages → Chat Completions
//	Response: CC chunk/response → Anthropic events/response
//
// Helper functions from the Responses bridges (anthropicImageToDataURI,
// extractAnthropicTextFromBlocks, fromResponsesCallID, sanitizeAnthropicToolUseInput,
// parseAnthropicSystemContentParts, isReasoningModel, mapAnthropicEffortToResponses,
// normalizeToolParameters) are reused so the conversion semantics stay identical.

// FORK-ANCHOR: cc-anthropic-bridge-thinking-signature-backfill-const（二开：CC 直桥空 thinking 签名补合成值）
//
// 与 service.syntheticThinkingSignature 同值；apicompat 包不能 import service，
// 两处常量必须保持一致（值一旦发布不要改）。
const ccAnthropicBridgeSyntheticThinkingSignature = "sub2api-native-thought-v1"

// ---------------------------------------------------------------------------
// Request: AnthropicRequest → ChatCompletionsRequest
// ---------------------------------------------------------------------------

// AnthropicToChatCompletionsRequest converts an Anthropic Messages request
// directly into a Chat Completions request, without transiting the Responses
// API. It is semantically equivalent to composing AnthropicToResponses +
// ResponsesToChatCompletionsRequest but avoids materializing the intermediate
// ResponsesRequest and the extra marshal/unmarshal cycle.
func AnthropicToChatCompletionsRequest(req *AnthropicRequest) (*ChatCompletionsRequest, error) {
	return AnthropicToChatCompletionsRequestWithMinOutputTokens(req, DefaultMinMaxOutputTokens)
}

// FORK-ANCHOR: ccf-low-drop-cache-control-metadata（二开：有意设计——Anthropic 的 cache_control
// 与 metadata.user_id 不在 Chat Completions 协议内，本桥显式丢弃：第三方 Chat 上游普遍不认
// cache_control，透传可能 400；metadata.user_id 在 Chat 协议无对应字段。是否映射成
// prompt_cache_options 记为待裁决项。金样测试
// TestCCFMCLowCacheControlAndMetadataDroppedLocked 锁定丢弃行为。）
// AnthropicToChatCompletionsRequestWithMinOutputTokens converts an Anthropic
// Messages request using the supplied max_completion_tokens floor.
func AnthropicToChatCompletionsRequestWithMinOutputTokens(req *AnthropicRequest, minOutputTokens int) (*ChatCompletionsRequest, error) {
	if req == nil {
		return nil, fmt.Errorf("anthropic request is nil")
	}

	messages, err := anthropicToChatMessages(req.System, req.Messages)
	if err != nil {
		return nil, err
	}

	out := &ChatCompletionsRequest{
		Model:    req.Model,
		Messages: messages,
		Stream:   req.Stream,
	}

	// FORK-ANCHOR: anthropic-chat-bridge-stop-sequences（二开：Anthropic stop_sequences 映射为 Chat stop，过滤空串）
	// Chat Completions 原生支持 stop（[]string）；过滤空串后为空则保持不写该字段。
	if len(req.StopSeqs) > 0 {
		stops := make([]string, 0, len(req.StopSeqs))
		for _, seq := range req.StopSeqs {
			if seq == "" {
				continue
			}
			stops = append(stops, seq)
		}
		if len(stops) > 0 {
			stopJSON, err := json.Marshal(stops)
			if err != nil {
				return nil, fmt.Errorf("marshal stop_sequences: %w", err)
			}
			out.Stop = stopJSON
		}
	}

	// Sampling params: reasoning models (gpt-5.x) reject temperature/top_p.
	if !isReasoningModel(req.Model) {
		out.Temperature = req.Temperature
		out.TopP = req.TopP
	}

	if req.MaxTokens > 0 {
		v := req.MaxTokens
		if v < minOutputTokens {
			v = minOutputTokens
		}
		out.MaxCompletionTokens = &v
	}

	// Tools: Anthropic input_schema is a JSON Schema, directly usable as Chat
	// function parameters. Anthropic server tools cannot run on the client.
	if len(req.Tools) > 0 {
		tools := anthropicToolsToChatTools(req.Tools)
		if len(tools) > 0 {
			out.Tools = tools
		}
	}

	// tool_choice is only forwarded when tools survived the conversion
	// (upstream rejects tool_choice without tools), and a named choice only when
	// it points at a declared tool — mirroring responsesToolChoiceToChatToolChoice,
	// chat upstreams 400 on tool_choice referencing an unknown tool.
	if len(out.Tools) > 0 && len(req.ToolChoice) > 0 {
		declared := make(map[string]bool, len(out.Tools))
		for _, tool := range out.Tools {
			if tool.Function != nil {
				declared[tool.Function.Name] = true
			}
		}
		tc, err := convertAnthropicToolChoiceToChat(req.ToolChoice, declared)
		if err != nil {
			return nil, fmt.Errorf("convert tool_choice: %w", err)
		}
		if len(tc) > 0 {
			out.ToolChoice = tc
		}
	}

	// Match the Responses bridge, including an explicit thinking disable.
	out.ReasoningEffort = anthropicReasoningEffort(req)

	parallelToolCalls := true
	if len(out.ToolChoice) > 0 {
		parallelToolCalls = anthropicParallelToolCalls(req.ToolChoice)
	}
	out.ParallelToolCalls = &parallelToolCalls

	return out, nil
}

// anthropicToChatMessages converts the Anthropic system field + message list
// into Chat Completions messages. It mirrors convertAnthropicToResponsesInput +
// responsesInputToChatMessages but produces ChatMessage directly.
func anthropicToChatMessages(system json.RawMessage, msgs []AnthropicMessage) ([]ChatMessage, error) {
	var messages []ChatMessage

	// System prompt → system message. parseAnthropicSystemContentParts handles
	// both string and []block forms and filters the billing header.
	if len(system) > 0 {
		sysParts, err := parseAnthropicSystemContentParts(system)
		if err != nil {
			return nil, err
		}
		if len(sysParts) > 0 {
			text := joinResponsesContentPartText(sysParts)
			if text != "" {
				content, _ := json.Marshal(text)
				messages = append(messages, ChatMessage{Role: "system", Content: content})
			}
		}
	}

	for _, m := range msgs {
		converted, err := anthropicMsgToChatMessages(m)
		if err != nil {
			return nil, err
		}
		messages = append(messages, converted...)
	}

	return normalizeChatMessages(messages), nil
}

// anthropicMsgToChatMessages converts one Anthropic message into one or more
// Chat messages. tool_result blocks become standalone "tool" role messages
// (the Chat Completions convention); text/image blocks stay in a user message;
// assistant tool_use blocks become tool_calls on the assistant message.
func anthropicMsgToChatMessages(m AnthropicMessage) ([]ChatMessage, error) {
	switch m.Role {
	case "assistant":
		return anthropicAssistantToChatMessages(m.Content)
	default: // "user" and any unknown role
		return anthropicUserToChatMessages(m.Content)
	}
}

// anthropicUserToChatMessages handles an Anthropic user message. Content may be
// a plain string or an array of blocks. tool_result blocks are extracted into
// standalone "tool" role messages; images inside tool_results are lifted into a
// follow-up user message as image_url parts (the Responses bridge does the same
// — function_call_output only accepts strings, so images must travel separately).
func anthropicUserToChatMessages(raw json.RawMessage) ([]ChatMessage, error) {
	// Plain string → single user message.
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		content, _ := json.Marshal(s)
		return []ChatMessage{{Role: "user", Content: content}}, nil
	}

	var blocks []AnthropicContentBlock
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil, err
	}

	var out []ChatMessage
	var toolResultMediaParts []ChatContentPart

	// tool_result → "tool" role messages, text extracted; media deferred.
	for _, b := range blocks {
		if b.Type != "tool_result" {
			continue
		}
		// FORK-ANCHOR: cc-anthropic-bridge-tool-result-id-required（二开：tool_result 缺 tool_use_id 直接报错，避免向 Chat 上游发无 tool_call_id 的 role=tool 消息）
		if strings.TrimSpace(b.ToolUseID) == "" {
			return nil, fmt.Errorf("tool_result missing tool_use_id")
		}
		text, mediaParts := ccAnthropicToolResultContent(b)
		content, _ := json.Marshal(text)
		out = append(out, ChatMessage{
			Role:       "tool",
			Content:    content,
			ToolCallID: b.ToolUseID,
		})
		toolResultMediaParts = append(toolResultMediaParts, mediaParts...)
	}

	// Remaining text + media blocks → user message. The double-conversion path
	// (responsesContentPartsToChatContent) folds text-only content into a single
	// string joined with "\n\n" and only uses the parts-array form when a media
	// part is present — strict chat upstreams reject array content — so the direct
	// bridge preserves that folding.
	var textParts []string
	var parts []ChatContentPart
	hasMedia := false
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if b.Text != "" {
				textParts = append(textParts, b.Text)
				parts = append(parts, ChatContentPart{Type: "text", Text: b.Text})
			}
		case "image":
			// FORK-ANCHOR: cc-anthropic-bridge-image-file-id-source（二开：image source.type=file(file_id) 透传为 image_url.file_id）
			if part := ccAnthropicImagePart(b.Source); part != nil {
				hasMedia = true
				parts = append(parts, *part)
			} else {
				textParts = append(textParts, ccAnthropicUnsupportedImageText)
				parts = append(parts, ChatContentPart{Type: "text", Text: ccAnthropicUnsupportedImageText})
			}
		case "document":
			// FORK-ANCHOR: cc-anthropic-bridge-document-block（二开：document 块转为 Chat file part，保留 base64/file_id 与标题）
			if part := ccAnthropicDocumentPart(b); part != nil {
				hasMedia = true
				parts = append(parts, *part)
			} else {
				note := ccAnthropicDocumentFallbackText(b)
				textParts = append(textParts, note)
				parts = append(parts, ChatContentPart{Type: "text", Text: note})
			}
		}
	}
	if len(toolResultMediaParts) > 0 {
		hasMedia = true
		parts = append(parts, toolResultMediaParts...)
	}

	if !hasMedia {
		if len(textParts) > 0 {
			content, _ := json.Marshal(strings.Join(textParts, "\n\n"))
			out = append(out, ChatMessage{Role: "user", Content: content})
		}
		return out, nil
	}

	content, err := json.Marshal(parts)
	if err != nil {
		return nil, err
	}
	out = append(out, ChatMessage{Role: "user", Content: content})

	return out, nil
}

// FORK-ANCHOR: cc-anthropic-bridge-image-file-id-source（二开：CC 直桥 image 源支持 url/base64 与 file(file_id)；不可用时返回 nil 由调用方保留说明文本）
func ccAnthropicImagePart(src *AnthropicImageSource) *ChatContentPart {
	if src == nil {
		return nil
	}
	if src.Type == "file" {
		fileID := strings.TrimSpace(src.FileID)
		if fileID == "" {
			return nil
		}
		return &ChatContentPart{Type: "image_url", ImageURL: &ChatImageURL{FileID: fileID}}
	}
	if uri := anthropicImageToDataURI(src); uri != "" {
		return &ChatContentPart{Type: "image_url", ImageURL: &ChatImageURL{URL: uri}}
	}
	return nil
}

// FORK-ANCHOR: cc-anthropic-bridge-document-block（二开：CC 直桥 document 块转为 Chat file part，base64 → file_data，file_id → file_id，title → filename）
func ccAnthropicDocumentPart(b AnthropicContentBlock) *ChatContentPart {
	if b.Source == nil {
		return nil
	}
	file := &ChatFile{Filename: strings.TrimSpace(b.Title)}
	switch b.Source.Type {
	case "base64":
		if strings.TrimSpace(b.Source.Data) == "" {
			return nil
		}
		mediaType := strings.TrimSpace(b.Source.MediaType)
		if mediaType == "" {
			mediaType = "application/octet-stream"
		}
		file.FileData = "data:" + mediaType + ";base64," + b.Source.Data
	case "file":
		fileID := strings.TrimSpace(b.Source.FileID)
		if fileID == "" {
			return nil
		}
		file.FileID = fileID
	default:
		return nil
	}
	return &ChatContentPart{Type: "file", File: file}
}

const ccAnthropicUnsupportedImageText = "[image: unsupported source]"

// FORK-ANCHOR: cc-anthropic-bridge-document-block（二开：不可转换的 document 保留可读说明文本，不静默丢弃）
func ccAnthropicDocumentFallbackText(b AnthropicContentBlock) string {
	if title := strings.TrimSpace(b.Title); title != "" {
		return "[document: " + title + "]"
	}
	if b.Source != nil {
		if url := strings.TrimSpace(b.Source.URL); url != "" {
			return "[document: " + url + "]"
		}
	}
	return "[document: unsupported source]"
}

// FORK-ANCHOR: cc-anthropic-bridge-tool-result-media-content（二开：tool_result 内 image file_id 与 document 保留为媒体分片；规则与共享 convertToolResultOutput 一致但仅用于 CC 直桥）
func ccAnthropicToolResultContent(b AnthropicContentBlock) (string, []ChatContentPart) {
	if len(b.Content) == 0 {
		return formatAnthropicToolResultOutput("(empty)", b.IsError), nil
	}

	var s string
	if err := json.Unmarshal(b.Content, &s); err == nil {
		if s == "" {
			s = "(empty)"
		}
		return formatAnthropicToolResultOutput(s, b.IsError), nil
	}

	var inner []AnthropicContentBlock
	if err := json.Unmarshal(b.Content, &inner); err != nil {
		return formatAnthropicToolResultOutput("(empty)", b.IsError), nil
	}

	var textParts []string
	var mediaParts []ChatContentPart
	for _, ib := range inner {
		switch ib.Type {
		case "text":
			if ib.Text != "" {
				textParts = append(textParts, ib.Text)
			}
		case "image":
			if part := ccAnthropicImagePart(ib.Source); part != nil {
				mediaParts = append(mediaParts, *part)
			} else {
				textParts = append(textParts, ccAnthropicUnsupportedImageText)
			}
		case "document":
			if part := ccAnthropicDocumentPart(ib); part != nil {
				mediaParts = append(mediaParts, *part)
			} else {
				textParts = append(textParts, ccAnthropicDocumentFallbackText(ib))
			}
		}
	}

	text := strings.Join(textParts, "\n\n")
	if text == "" {
		text = "(empty)"
	}
	return formatAnthropicToolResultOutput(text, b.IsError), mediaParts
}

// anthropicAssistantToChatMessages handles an Anthropic assistant message.
// Text content → assistant message content; tool_use blocks → tool_calls on the
// same assistant message; thinking blocks → reasoning_content, but only on a
// message that carries tool calls (see anthropicThinkingToReasoningContent).
func anthropicAssistantToChatMessages(raw json.RawMessage) ([]ChatMessage, error) {
	// Plain string → single assistant message.
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		content, _ := json.Marshal(s)
		return []ChatMessage{{Role: "assistant", Content: content}}, nil
	}

	var blocks []AnthropicContentBlock
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil, err
	}

	msg := ChatMessage{Role: "assistant"}
	text := extractAnthropicTextFromBlocks(blocks)
	if text != "" {
		content, _ := json.Marshal(text)
		msg.Content = content
	}

	for _, b := range blocks {
		if b.Type != "tool_use" {
			continue
		}
		args := "{}"
		// FORK-ANCHOR: cc-anthropic-bridge-tool-input-object-request（二开：仅当 input 是合法 JSON 对象时才直传，null/数组/字符串/空白归一为 {}）
		if trimmed := strings.TrimSpace(string(b.Input)); strings.HasPrefix(trimmed, "{") && json.Valid([]byte(trimmed)) {
			args = trimmed
		}
		msg.ToolCalls = append(msg.ToolCalls, ChatToolCall{
			ID:   b.ID,
			Type: "function",
			Function: ChatFunctionCall{
				Name:      b.Name,
				Arguments: args,
			},
		})
	}

	msg.ReasoningContent = anthropicThinkingToReasoningContent(blocks, len(msg.ToolCalls) > 0)

	// A turn carrying only thinking (or nothing at all) has neither content nor
	// tool_calls and would serialize to {"role":"assistant"}, which strict
	// upstreams reject with 400. Skip the turn: no tool_use means no tool reply
	// can legitimately follow it, and normalizeChatMessages already drops orphan
	// tool replies, so the remaining role order stays valid.
	// FORK-ANCHOR: cc-anthropic-bridge-empty-assistant-guard（二开：跳过无正文、无 tool_calls 的 assistant 空壳）
	if len(msg.ToolCalls) == 0 && msg.ReasoningContent == "" && len(msg.Content) == 0 {
		return nil, nil
	}

	return []ChatMessage{msg}, nil
}

// anthropicThinkingToReasoningContent folds thinking blocks back into the
// Chat Completions reasoning_content field.
//
// chatMessageToAnthropicBlocks emits the upstream's reasoning_content as a
// thinking block on the way out, so a multi-turn client echoes it back on the
// next request; dropping it here made the bridge lose exactly what it had just
// produced. DeepSeek's thinking mode requires the reasoning_content that
// produced a tool call to be replayed on that assistant message and answers
// 400 otherwise, which is why buildChatMessagesFromItems already carries
// pendingReasoning onto assistant tool-call messages in the Responses→Chat
// bridge. hasToolCalls keeps the scope identical to that sibling: reasoning
// rides along with tool calls only, never on a plain assistant text turn.
//
// redacted_thinking blocks and signature-only placeholders carry no plaintext
// and contribute nothing. Multiple blocks join with "\n", matching
// extractResponsesReasoningText.
func anthropicThinkingToReasoningContent(blocks []AnthropicContentBlock, hasToolCalls bool) string {
	if !hasToolCalls {
		return ""
	}
	var parts []string
	for _, b := range blocks {
		if b.Type == "thinking" && b.Thinking != "" {
			parts = append(parts, b.Thinking)
		}
	}
	return strings.Join(parts, "\n")
}

func unsupportedAnthropicServerTool(toolType string) bool {
	switch toolType {
	case "code_execution_20250522", "code_execution_20250825", "code_execution_20260120", "code_execution_20260521",
		"web_fetch_20250910", "web_fetch_20260209", "web_fetch_20260309", "web_fetch_20260318",
		"advisor_20260301",
		"tool_search_tool_regex_20251119", "tool_search_tool_bm25_20251119":
		return true
	}
	return false
}

// anthropicToolsToChatTools maps Anthropic tool definitions to Chat Completions
// function tools. Identify server tools by type: client tools such as
// computer use can also omit input_schema.
func anthropicToolsToChatTools(tools []AnthropicTool) []ChatTool {
	var out []ChatTool
	for _, t := range tools {
		if strings.HasPrefix(t.Type, "web_search") {
			continue
		}
		if unsupportedAnthropicServerTool(t.Type) {
			continue
		}
		// FORK-ANCHOR: responses-nested-function-tool (二开：无 name 的工具不能下发)
		if strings.TrimSpace(t.Name) == "" {
			continue
		}
		out = append(out, ChatTool{
			Type: "function",
			Function: &ChatFunction{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  normalizeToolParameters(t.InputSchema),
				Strict:      boolPtr(false),
			},
		})
	}
	return out
}

// convertAnthropicToolChoiceToChat maps Anthropic tool_choice to Chat
// Completions tool_choice. A nil result means the choice is dropped: like the
// double-conversion path (responsesToolChoiceToChatToolChoice), a named choice
// pointing at an undeclared tool or an unknown choice type is not forwarded,
// because chat upstreams reject it.
//
//	{"type":"auto"}            → "auto"
//	{"type":"any"}             → "required"
//	{"type":"none"}            → "none"
//	{"type":"tool","name":"X"} → {"type":"function","function":{"name":"X"}} (X declared)
func convertAnthropicToolChoiceToChat(raw json.RawMessage, declared map[string]bool) (json.RawMessage, error) {
	var tc struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &tc); err != nil {
		return nil, err
	}

	switch tc.Type {
	case "auto":
		return json.Marshal("auto")
	case "any":
		return json.Marshal("required")
	case "none":
		return json.Marshal("none")
	case "tool":
		if tc.Name == "" || !declared[tc.Name] {
			return nil, nil
		}
		return json.Marshal(map[string]any{
			"type":     "function",
			"function": map[string]string{"name": tc.Name},
		})
	default:
		return nil, nil
	}
}

// joinResponsesContentPartText concatenates the text of input_text parts. Used
// for the system prompt where parseAnthropicSystemContentParts returns
// ResponsesContentPart values.
func joinResponsesContentPartText(parts []ResponsesContentPart) string {
	var texts []string
	for _, p := range parts {
		if p.Type == "input_text" && p.Text != "" {
			texts = append(texts, p.Text)
		}
	}
	return strings.Join(texts, "\n\n")
}

// ---------------------------------------------------------------------------
// Non-streaming response: ChatCompletionsResponse → AnthropicResponse
// ---------------------------------------------------------------------------

// FORK-ANCHOR: cc-anthropic-bridge-message-id-prefix（二开：M→C 响应/消息 id 统一 msg_ 前缀；空 id 生成 msg_+hex）
func anthropicMessageID(id string) string {
	if trimmed := strings.TrimSpace(id); trimmed != "" {
		if strings.HasPrefix(trimmed, "msg_") {
			return trimmed
		}
		return "msg_" + trimmed
	}
	return "msg_" + strings.TrimPrefix(generateResponsesID(), "resp_")
}

// ChatCompletionsResponseToAnthropic converts a Chat Completions response
// directly into an Anthropic Messages response, without materializing a
// ResponsesResponse. It is semantically equivalent to composing
// ChatCompletionsResponseToResponses + ResponsesToAnthropic.
func ChatCompletionsResponseToAnthropic(resp *ChatCompletionsResponse, model string) *AnthropicResponse {
	out := &AnthropicResponse{
		Type:  "message",
		Role:  "assistant",
		Model: model,
		Usage: chatUsageToAnthropicUsage(nil),
		// FORK-ANCHOR: cc-anthropic-bridge-stop-sequence-present-response（二开：M→C 非流式响应始终输出 stop_sequence 键）
		StopSequencePresent: true,
	}

	if resp != nil {
		out.ID = resp.ID
		if out.Model == "" {
			out.Model = resp.Model
		}

		if len(resp.Choices) > 0 {
			// FORK-ANCHOR: cc-anthropic-bridge-nonstream-choice-zero（二开：非流式按 choice.Index==0 选择候选，全部非 0 时回退首元素）
			choice := resp.Choices[0]
			for _, candidate := range resp.Choices {
				if candidate.Index == 0 {
					choice = candidate
					break
				}
			}
			out.Content = chatMessageToAnthropicBlocks(choice.Message)
			out.StopReason = AnthropicStopReasonPtr(chatFinishReasonToAnthropicStopReason(choice.FinishReason, out.Content))
			// "length" → "max_tokens" is handled by chatFinishReasonToAnthropicStopReason;
			// Anthropic conveys max-tokens via stop_reason only, no incomplete_details field.
		}
		if resp.Usage != nil {
			out.Usage = chatUsageToAnthropicUsage(resp.Usage)
		}
	}

	if len(out.Content) == 0 {
		out.Content = []AnthropicContentBlock{{Type: "text", Text: ""}}
	}
	// Empty choices / nil response never enter the choices branch above; the
	// double-conversion path still reports a completed turn ("end_turn"), and
	// stop_reason null/"" is invalid for completed non-stream responses.
	if AnthropicStopReasonString(out.StopReason) == "" {
		out.StopReason = AnthropicStopReasonPtr(chatFinishReasonToAnthropicStopReason("", out.Content))
	}
	// FORK-ANCHOR: cc-anthropic-bridge-message-id-prefix（二开：M→C 响应 id 统一 msg_ 前缀）
	out.ID = anthropicMessageID(out.ID)

	return out
}

// ccAnthropicThinkingSignature 返回 thinking 块应带的签名：已有签名原样保留
// （只补空、不覆盖）；空正文不补签（避免造出尾部空 thinking）；其余补合成签名，
// 让严格客户端（如 dsh pi-ai，allowEmptySignature 默认 false）保留 thinking 块回放。
func ccAnthropicThinkingSignature(existing, thinking string) string {
	if strings.TrimSpace(existing) != "" {
		return existing
	}
	if strings.TrimSpace(thinking) == "" {
		return ""
	}
	return ccAnthropicBridgeSyntheticThinkingSignature
}

// chatMessageToAnthropicBlocks converts a Chat Completions message into
// Anthropic content blocks. Reasoning content → thinking block; text content →
// text block; tool_calls → tool_use blocks. Mirrors chatMessageToResponsesOutput
// + the reasoning→thinking mapping in ResponsesToAnthropic.
func chatMessageToAnthropicBlocks(message ChatMessage) []AnthropicContentBlock {
	var blocks []AnthropicContentBlock
	reasoning := message.reasoningText()

	if reasoning != "" {
		// FORK-ANCHOR: cc-anthropic-bridge-thinking-signature-backfill-nonstream（二开：空签名 thinking 块补合成签名，避免严格客户端回放改标成 text 造成思考泄露）
		blocks = append(blocks, AnthropicContentBlock{
			Type:      "thinking",
			Thinking:  reasoning,
			Signature: ccAnthropicThinkingSignature("", reasoning),
		})
	}

	text := chatMessageContentText(message.Content)
	duplicatedReasoning := reasoning != "" && text == reasoning
	var visibleText string
	var leakedThinking []string
	if !duplicatedReasoning {
		visibleText, leakedThinking = ccSplitThinkingTagsFromText(text)
	}
	for _, thinking := range leakedThinking {
		if strings.TrimSpace(thinking) == "" {
			continue
		}
		blocks = append(blocks, AnthropicContentBlock{
			Type:      "thinking",
			Thinking:  thinking,
			Signature: ccAnthropicThinkingSignature("", thinking),
		})
	}
	text = visibleText
	// FORK-ANCHOR: cc-anthropic-bridge-refusal-visible-nonstream（二开：Chat message.refusal 转为可见 text 块，避免 refusal-only 响应被判空换号）
	refusal := visibleOpenAIRefusal(message.Refusal)
	// 不再把无正文响应的 reasoning 复制成可见 text；推理内容只保留在 thinking 块。
	// FORK-ANCHOR: anthropic-chat-bridge-empty-text-only-when-no-blocks（二开：仅无可见文本且没有任何其它块时才追加空 text 占位）
	// 仅 reasoning 已有 thinking 块、或有 tool_calls、或有 refusal 文本时不再追加 Text 为空的 text 块；
	// 完全无块（无 reasoning、无泄露 thinking、无 tool_calls、无 refusal）时保留单条空 text 占位。
	if text != "" || (len(blocks) == 0 && len(message.ToolCalls) == 0 && refusal == "") {
		blocks = append(blocks, AnthropicContentBlock{Type: "text", Text: text})
	}
	if refusal != "" {
		blocks = append(blocks, AnthropicContentBlock{Type: "text", Text: refusal})
	}

	for _, toolCall := range message.ToolCalls {
		// FORK-ANCHOR: cc-anthropic-bridge-nameless-tool-drop-nonstream（二开：缺 name 的 tool_call 不产出空 name 的 tool_use 块）
		if strings.TrimSpace(toolCall.Function.Name) == "" {
			continue
		}
		arguments := toolCall.Function.Arguments
		if strings.TrimSpace(arguments) == "" {
			arguments = "{}"
		}
		// FORK-ANCHOR: anthropic-tool-use-id-fallback-cc-nonstream（二开：非流式 CC 响应缺 tool_call id 时兜底生成非空 tool_use id）
		// FORK-ANCHOR: cc-anthropic-bridge-tool-input-object-nonstream（二开：复用 anthropicToolUseInput 校验 arguments 为合法 JSON 对象，非法/非对象回退 {}）
		blocks = append(blocks, AnthropicContentBlock{
			Type:  "tool_use",
			ID:    anthropicToolUseID(toolCall.ID),
			Name:  toolCall.Function.Name,
			Input: anthropicToolUseInput("", toolCall.Function.Name, arguments),
		})
	}

	return blocks
}

// chatFinishReasonToAnthropicStopReason maps Chat Completions finish_reason to
// Anthropic stop_reason.
//
//	"length"         → "max_tokens"
//	"content_filter" → "refusal"
//	"tool_calls"     → "tool_use" (only when tool_use blocks are present, else "end_turn")
//	other            → "end_turn" (or "tool_use" if tool_use blocks present)
//
// "stop" and unknown reasons all map to a completed response
// in the double-conversion path, which then derives stop_reason from the blocks.
func chatFinishReasonToAnthropicStopReason(reason string, blocks []AnthropicContentBlock) string {
	switch reason {
	case "length":
		return "max_tokens"
	// FORK-ANCHOR: cc-anthropic-bridge-content-filter-refusal-nonstream（二开：content_filter 统一映射为 Anthropic refusal）
	case "content_filter":
		return "refusal"
	case "tool_calls":
		// FORK-ANCHOR: cc-anthropic-bridge-tool-calls-requires-tool-block（二开：只有实际产出 tool_use 块时才返回 tool_use）
		if containsAnthropicToolUseBlock(blocks) {
			return "tool_use"
		}
		return "end_turn"
	default:
		if containsAnthropicToolUseBlock(blocks) {
			return "tool_use"
		}
		return "end_turn"
	}
}

// chatUsageToAnthropicUsage converts Chat Completions token usage to Anthropic
// usage shape. Mirrors ChatUsageToResponsesUsage + anthropicUsageFromResponsesUsage.
func chatUsageToAnthropicUsage(usage *ChatUsage) AnthropicUsage {
	if usage == nil {
		return AnthropicUsage{CacheCreationInputTokensPresent: true, CacheReadInputTokensPresent: true}
	}

	cachedTokens := 0
	cacheCreationTokens := usage.PromptTokensDetails.cacheCreationInputTokens()
	if usage.PromptTokensDetails != nil {
		cachedTokens = usage.PromptTokensDetails.CachedTokens
	}
	// FORK-ANCHOR: cc-anthropic-bridge-deepseek-cache-usage（二开：无 prompt_tokens_details.cached_tokens 时回退 DeepSeek prompt_cache_hit_tokens）
	if cachedTokens == 0 && usage.PromptCacheHitTokens != nil && *usage.PromptCacheHitTokens > 0 {
		cachedTokens = *usage.PromptCacheHitTokens
	}

	inputTokens := usage.PromptTokens - cachedTokens - cacheCreationTokens
	if inputTokens < 0 {
		inputTokens = 0
	}

	// FORK-ANCHOR: cc-anthropic-bridge-output-tokens-details（二开：completion_tokens_details.reasoning_tokens
	// 映射到 output_tokens_details.thinking_tokens，与 R→C-04 的 Responses 方向口径一致）
	var outputDetails *AnthropicOutputTokensDetails
	if usage.CompletionTokensDetails != nil && usage.CompletionTokensDetails.ReasoningTokens > 0 {
		thinking := usage.CompletionTokensDetails.ReasoningTokens
		if thinking > usage.CompletionTokens {
			thinking = usage.CompletionTokens
		}
		outputDetails = &AnthropicOutputTokensDetails{ThinkingTokens: thinking}
	}

	return AnthropicUsage{
		InputTokens:                     inputTokens,
		OutputTokens:                    usage.CompletionTokens,
		CacheReadInputTokens:            cachedTokens,
		CacheCreationInputTokens:        cacheCreationTokens,
		CacheCreationInputTokensPresent: true,
		CacheReadInputTokensPresent:     true,
		OutputTokensDetails:             outputDetails,
	}
}

// ---------------------------------------------------------------------------
// Streaming: ChatCompletionsChunk → []AnthropicStreamEvent (stateful converter)
// ---------------------------------------------------------------------------

type ccPendingToolCall struct {
	Index      int
	CallID     string
	Name       string
	NameSeen   bool
	Announced  bool
	Closed     bool
	ArgsBuffer strings.Builder
}

// ChatCompletionsToAnthropicStreamState tracks state while converting Chat
// Completions SSE chunks directly into Anthropic SSE events. It collapses the
// ChatCompletionsToResponsesStreamState + ResponsesEventToAnthropicState pair
// into one state machine.
type ChatCompletionsToAnthropicStreamState struct {
	MessageStartSent bool
	MessageStopSent  bool

	// Current content block lifecycle.
	ContentBlockIndex   int
	ContentBlockOpen    bool
	CurrentBlockType    string // "text" | "thinking" | "tool_use"
	CurrentToolName     string
	CurrentToolHadDelta bool
	HasToolCall         bool

	// FORK-ANCHOR: cc-anthropic-bridge-thinking-signature-backfill-stream（二开：跟踪当前 thinking 块签名状态）
	// CC 上游不发 thinking 签名；关闭 thinking 块时若整块既无签名又收到过非空白正文，
	// 在 content_block_stop 前补发一条合成 signature_delta（只补空、不覆盖已有签名；
	// 空正文块不补签，避免造出尾部空 thinking）。
	currentThinkingSigned  bool
	currentThinkingHasText bool

	// FORK-ANCHOR: cc-anthropic-bridge-thinking-tag-guard
	// 部分上游把思考包在 content 的 <thinking> 等标签里返回；仅在正文以这些
	// 标签开头时启用解析，把标签内容搬回 thinking 块，避免进入可见正文。
	textGuard ccTextGuard

	// FORK-ANCHOR: cc-anthropic-bridge-reasoning-copy-guard
	// 整段推理被上游原样复制进 content 时，不再作为可见正文重复显示。
	dupGuard ccReasoningDuplicateGuard

	// Tool calls keyed by the upstream tool_call index. Anthropic SSE requires
	// sequential content_block lifecycles: at most one tool_use block stays open
	// and streams live deltas, while sibling parallel tool_calls announced
	// upfront or interleaved across chunks buffer their call ID, name, and
	// argument fragments until the active block finishes.
	activeToolIdx     *int
	toolOrder         []int
	pendingTools      map[int]*ccPendingToolCall
	toolBlockIndex    map[int]int
	toolAnnounced     map[int]bool
	toolName          map[int]string
	pendingToolCallID map[int]string
	pendingToolArgs   map[int]*strings.Builder

	// Reasoning (DeepSeek-style): reasoning_content streamed before content.
	// No separate reasoning block index — it uses ContentBlockIndex like the
	// Responses bridge's ReasoningIndex, but since blocks are sequential we
	// reuse the single ContentBlockIndex counter.

	FinishReason string

	InputTokens              int
	OutputTokens             int
	CacheReadInputTokens     int
	CacheCreationInputTokens int
	// FORK-ANCHOR: cc-anthropic-bridge-output-tokens-details（二开：流式 message_delta 复用 output_tokens_details）
	OutputTokensDetails *AnthropicOutputTokensDetails

	ResponseID string
	Model      string
	Created    int64
}

// NewChatCompletionsToAnthropicStreamState returns an initialized stream state.
func NewChatCompletionsToAnthropicStreamState(model string) *ChatCompletionsToAnthropicStreamState {
	return &ChatCompletionsToAnthropicStreamState{
		// FORK-ANCHOR: cc-anthropic-bridge-message-id-prefix（二开：流式默认响应 id 使用 msg_ 前缀）
		ResponseID:        anthropicMessageID(""),
		Model:             model,
		Created:           time.Now().Unix(),
		pendingTools:      make(map[int]*ccPendingToolCall),
		toolBlockIndex:    make(map[int]int),
		toolAnnounced:     make(map[int]bool),
		toolName:          make(map[int]string),
		pendingToolCallID: make(map[int]string),
		pendingToolArgs:   make(map[int]*strings.Builder),
	}
}

// ccGuardEmitSpans 把通用思考标签守卫输出的文本片段映射到 Anthropic 事件：
// thinking 片段进 thinking 块，其余进 text 块。
func (s *ChatCompletionsToAnthropicStreamState) ccGuardEmitSpans(spans []ccTextSpan) []AnthropicStreamEvent {
	var events []AnthropicStreamEvent
	for _, span := range spans {
		if span.Text == "" {
			continue
		}
		kind := span.Kind
		// FORK-ANCHOR: cc-anthropic-bridge-tag-guard-thinking-after-text（二开：text 块上已开着时
		// 守卫新产出的 thinking 片段降级并入 text。Anthropic 要求 thinking 位于首个内容块或仅与
		// tool_use 交错；正文块进行中再新开 thinking 块会破坏块顺序，降级为可见 text。
		// tool_use 块之后的 thinking 不降级：交错思考是合法形态，
		// TestRound5TagGuardToolCallThenTaggedText 已锁定该行为。）
		if kind == ccTextSpanThinking && s.ContentBlockOpen && s.CurrentBlockType == "text" {
			kind = ccTextSpanText
		}
		if kind == ccTextSpanThinking {
			events = append(events, ensureCCAnthropicThinkingBlock(s)...)
			if strings.TrimSpace(span.Text) != "" {
				s.currentThinkingHasText = true
			}
			events = append(events, ccAnthropicDelta(s, &AnthropicDelta{
				Type:     "thinking_delta",
				Thinking: span.Text,
			})...)
			continue
		}
		events = append(events, closeCCAnthropicBlockIfOpen(s, "thinking")...)
		events = append(events, ensureCCAnthropicTextBlock(s)...)
		events = append(events, ccAnthropicDelta(s, &AnthropicDelta{
			Type: "text_delta",
			Text: span.Text,
		})...)
	}
	return events
}

// FORK-ANCHOR: cc-anthropic-bridge-late-reasoning-drop（二开：reasoning 只允许在首个内容块之前到达；已有非 thinking 块或块索引>0 时视为 late reasoning 丢弃）
func (s *ChatCompletionsToAnthropicStreamState) acceptsCCAnthropicReasoning() bool {
	if s.ContentBlockIndex > 0 {
		return false
	}
	if s.ContentBlockOpen && s.CurrentBlockType != "thinking" {
		return false
	}
	return true
}

// ChatCompletionsChunkToAnthropicEvents converts one Chat Completions stream
// chunk into zero or more Anthropic stream events, updating state as it goes.
func ChatCompletionsChunkToAnthropicEvents(
	chunk *ChatCompletionsChunk,
	state *ChatCompletionsToAnthropicStreamState,
) []AnthropicStreamEvent {
	if chunk == nil || state == nil {
		return nil
	}
	if chunk.ID != "" {
		// FORK-ANCHOR: cc-anthropic-bridge-message-id-prefix（二开：流式响应 id 规范 msg_ 前缀）
		state.ResponseID = anthropicMessageID(chunk.ID)
	}
	if state.Model == "" && chunk.Model != "" {
		state.Model = chunk.Model
	}

	// Usage in a streaming chunk (include_usage) arrives in its own chunk,
	// often with empty choices. Capture it for the finalize message_delta.
	if chunk.Usage != nil {
		u := chatUsageToAnthropicUsage(chunk.Usage)
		state.InputTokens = u.InputTokens
		state.OutputTokens = u.OutputTokens
		state.CacheReadInputTokens = u.CacheReadInputTokens
		state.CacheCreationInputTokens = u.CacheCreationInputTokens
		state.OutputTokensDetails = u.OutputTokensDetails
	}

	var events []AnthropicStreamEvent
	events = append(events, ensureCCAnthropicMessageStart(state)...)

	for _, choice := range chunk.Choices {
		// Anthropic Messages 单次请求只有一个输出流（对应上游 n=1）。上游 n>1 时
		// 同一 chunk 会带多个候选，全部转换会让不同候选的文本块与工具块在一条流里
		// 交错；只处理 index 0 的候选，与 C→R 方向的流式过滤保持一致（缺省 index
		// 反序列化为 0，仍按首个候选处理）。usage-only chunk 没有 choices，不受影响。
		if choice.Index != 0 {
			continue
		}
		// Reasoning content → thinking block.
		// FORK-ANCHOR: cc-anthropic-bridge-late-reasoning-drop（二开：已有非 thinking 块开启或块索引>0 时丢弃迟到 reasoning，保持 thinking 为首块）
		reasoning := choice.Delta.reasoningText()
		if reasoning != nil && *reasoning != "" && state.acceptsCCAnthropicReasoning() {
			state.dupGuard.appendReasoning(*reasoning)
			events = append(events, ensureCCAnthropicThinkingBlock(state)...)
			if strings.TrimSpace(*reasoning) != "" {
				state.currentThinkingHasText = true
			}
			events = append(events, ccAnthropicDelta(state, &AnthropicDelta{
				Type:     "thinking_delta",
				Thinking: *reasoning,
			})...)
		}

		// Text content → text block；以思考标签开头的 tracing 内容由 guard 搬入 thinking。
		if choice.Delta.Content != nil && *choice.Delta.Content != "" {
			events = append(events, state.dupGuard.feed(state, *choice.Delta.Content)...)
		}

		// FORK-ANCHOR: cc-anthropic-bridge-refusal-visible-stream（二开：delta.refusal 走与正文相同的文本管线输出 text_delta）
		if choice.Delta.Refusal != nil && strings.TrimSpace(*choice.Delta.Refusal) != "" {
			events = append(events, state.dupGuard.feed(state, *choice.Delta.Refusal)...)
		}

		// Tool calls → tool_use blocks.
		for _, toolCall := range choice.Delta.ToolCalls {
			events = append(events, state.dupGuard.flush(state)...)
			events = append(events, state.ccGuardEmitSpans(state.textGuard.finish())...)
			events = append(events, closeCCAnthropicBlockIfOpen(state, "thinking")...)
			events = append(events, handleCCAnthropicToolCall(state, &toolCall)...)
		}

		if choice.FinishReason != nil && *choice.FinishReason != "" {
			state.FinishReason = *choice.FinishReason
		}
	}

	return events
}

// FinalizeChatCompletionsAnthropicStream emits terminal Anthropic events
// (close open blocks + flush queued parallel tools + message_delta + message_stop)
// when the stream ends.
func FinalizeChatCompletionsAnthropicStream(state *ChatCompletionsToAnthropicStreamState) []AnthropicStreamEvent {
	if state == nil || state.MessageStopSent {
		return nil
	}

	var events []AnthropicStreamEvent
	if !state.MessageStartSent {
		events = append(events, ensureCCAnthropicMessageStart(state)...)
	}
	events = append(events, state.dupGuard.flush(state)...)
	events = append(events, state.ccGuardEmitSpans(state.textGuard.finish())...)

	if state.ContentBlockOpen && state.CurrentBlockType != "tool_use" {
		events = append(events, closeCCAnthropicBlock(state)...)
	}
	events = append(events, flushCCAnthropicToolBlocks(state, true)...)
	events = append(events, closeCCAnthropicBlock(state)...)

	stopReason := ccFinishReasonToAnthropicStopReason(state.FinishReason, state.HasToolCall)

	events = append(events,
		AnthropicStreamEvent{
			Type: "message_delta",
			Delta: &AnthropicDelta{
				StopReason: stopReason,
				// FORK-ANCHOR: cc-anthropic-bridge-stop-sequence-present-delta（二开：M→C message_delta 始终输出 stop_sequence 键）
				StopSequencePresent: true,
			},
			Usage: &AnthropicUsage{
				InputTokens:                     state.InputTokens,
				OutputTokens:                    state.OutputTokens,
				CacheReadInputTokens:            state.CacheReadInputTokens,
				CacheCreationInputTokens:        state.CacheCreationInputTokens,
				CacheCreationInputTokensPresent: true,
				CacheReadInputTokensPresent:     true,
				OutputTokensDetails:             state.OutputTokensDetails,
			},
		},
		AnthropicStreamEvent{Type: "message_stop"},
	)
	state.MessageStopSent = true
	return events
}

// FORK-ANCHOR: ccf-low-message-start-usage-zero（二开：已知限制——message_start 的 usage 恒为
// 全 0，input/output_tokens 以末尾 message_delta 为准：Chat 上游的 usage 只在收尾 chunk 给出，
// message_start 阶段拿不到真实用量，SSE 已发出也无法追改。金样测试
// TestCCFMCLowMessageStartUsageZeroLocked 锁定该口径。）
// ensureCCAnthropicMessageStart emits message_start on the first event.
func ensureCCAnthropicMessageStart(state *ChatCompletionsToAnthropicStreamState) []AnthropicStreamEvent {
	if state.MessageStartSent {
		return nil
	}
	state.MessageStartSent = true
	return []AnthropicStreamEvent{{
		Type: "message_start",
		Message: &AnthropicResponse{
			ID:         state.ResponseID,
			Type:       "message",
			Role:       "assistant",
			Content:    []AnthropicContentBlock{},
			Model:      state.Model,
			StopReason: nil, // JSON null; never ""
			Usage:      chatUsageToAnthropicUsage(nil),
		},
	}}
}

// ensureCCAnthropicThinkingBlock opens a thinking block if none is open.
func ensureCCAnthropicThinkingBlock(state *ChatCompletionsToAnthropicStreamState) []AnthropicStreamEvent {
	if state.ContentBlockOpen && state.CurrentBlockType == "thinking" {
		return nil
	}
	events := flushCCAnthropicToolBlocks(state, true)
	events = append(events, closeCCAnthropicBlock(state)...)
	idx := state.ContentBlockIndex
	state.ContentBlockOpen = true
	state.CurrentBlockType = "thinking"
	state.currentThinkingSigned = false
	state.currentThinkingHasText = false
	events = append(events, AnthropicStreamEvent{
		Type:  "content_block_start",
		Index: &idx,
		ContentBlock: &AnthropicContentBlock{
			Type:     "thinking",
			Thinking: "",
		},
	})
	return events
}

// ensureCCAnthropicTextBlock opens a text block if none is open.
func ensureCCAnthropicTextBlock(state *ChatCompletionsToAnthropicStreamState) []AnthropicStreamEvent {
	if state.ContentBlockOpen && state.CurrentBlockType == "text" {
		return nil
	}
	events := flushCCAnthropicToolBlocks(state, true)
	events = append(events, closeCCAnthropicBlock(state)...)
	idx := state.ContentBlockIndex
	state.ContentBlockOpen = true
	state.CurrentBlockType = "text"
	events = append(events, AnthropicStreamEvent{
		Type:  "content_block_start",
		Index: &idx,
		ContentBlock: &AnthropicContentBlock{
			Type: "text",
			Text: "",
		},
	})
	return events
}

func ensureCCPendingToolCall(state *ChatCompletionsToAnthropicStreamState, idx int) *ccPendingToolCall {
	if state.pendingTools == nil {
		state.pendingTools = make(map[int]*ccPendingToolCall)
	}
	if state.toolBlockIndex == nil {
		state.toolBlockIndex = make(map[int]int)
	}
	if state.toolAnnounced == nil {
		state.toolAnnounced = make(map[int]bool)
	}
	if state.toolName == nil {
		state.toolName = make(map[int]string)
	}
	if state.pendingToolCallID == nil {
		state.pendingToolCallID = make(map[int]string)
	}
	if state.pendingToolArgs == nil {
		state.pendingToolArgs = make(map[int]*strings.Builder)
	}
	if tool, ok := state.pendingTools[idx]; ok {
		return tool
	}
	tool := &ccPendingToolCall{Index: idx}
	state.pendingTools[idx] = tool
	state.toolOrder = append(state.toolOrder, idx)
	state.toolAnnounced[idx] = false
	return tool
}

// flushCCAnthropicToolBlocks advances the sequential Anthropic tool_use queue.
// When force is false, it opens the head-of-queue unclosed tool block once its
// name is known while keeping sibling parallel tools buffered. When force is
// true (stream finalize or transition back to non-tool blocks), it closes the
// active tool block and emits/closes every remaining buffered tool block in
// toolOrder; tools whose name never arrived are dropped (Anthropic tool_use
// requires a non-empty name).
func flushCCAnthropicToolBlocks(state *ChatCompletionsToAnthropicStreamState, force bool) []AnthropicStreamEvent {
	var events []AnthropicStreamEvent
	if !force {
		if state.activeToolIdx != nil || state.ContentBlockOpen {
			return nil
		}
		for _, candidateIdx := range state.toolOrder {
			candidate := state.pendingTools[candidateIdx]
			if candidate != nil && !candidate.Closed {
				if candidate.NameSeen {
					events = append(events, announceCCAnthropicToolBlock(state, candidateIdx, candidate.CallID, candidate.Name)...)
				}
				break
			}
		}
		return events
	}

	if state.ContentBlockOpen && state.CurrentBlockType == "tool_use" {
		events = append(events, closeCCAnthropicBlock(state)...)
	}
	for _, idx := range state.toolOrder {
		tool := state.pendingTools[idx]
		if tool == nil || tool.Closed {
			continue
		}
		// FORK-ANCHOR: cc-anthropic-bridge-nameless-tool-drop-stream（二开：收尾跳过缺 name 的挂起工具，不产出空 name 的 tool_use 块）
		if !tool.NameSeen || strings.TrimSpace(tool.Name) == "" {
			tool.Closed = true
			continue
		}
		if !tool.Announced {
			events = append(events, announceCCAnthropicToolBlock(state, idx, tool.CallID, tool.Name)...)
		}
		events = append(events, closeCCAnthropicBlock(state)...)
	}
	return events
}

// FORK-ANCHOR: ccf-low-tool-id-announce-frozen（二开：已知限制/有意设计——同 index 工具调用的
// ID 以 announce（content_block_start）时为准：内部 state 会被后到的非空 ID 覆盖，但块一旦
// announce 不再重发 content_block_start，客户端可见 ID 保持 announce 时的值；未 announce 时
// 最后一个非空 ID 生效、全程无 ID 则生成稳定占位 ID。这是安全口径：参数不会拼到错误块。
// 金样测试 TestCCFMCLowToolIDAnnounceFrozenLocked 与
// TestCCFMCLowToolIDStablePlaceholderLocked 锁定该行为。）
// handleCCAnthropicToolCall processes one upstream tool_call delta. At most one
// tool_use block is kept open at a time so parallel tool announcements or
// interleaved argument chunks never close an incomplete tool block early or
// emit deltas against an already-closed block index.
func handleCCAnthropicToolCall(state *ChatCompletionsToAnthropicStreamState, toolCall *ChatToolCall) []AnthropicStreamEvent {
	idx := 0
	if toolCall.Index != nil {
		idx = *toolCall.Index
	}

	var events []AnthropicStreamEvent
	if state.ContentBlockOpen && state.CurrentBlockType != "tool_use" {
		events = append(events, closeCCAnthropicBlock(state)...)
	}
	// FORK-ANCHOR: cc-anthropic-bridge-tool-use-flag-on-announce（二开：HasToolCall 改到真正 announce tool_use 块时置位，nameless 工具不误报 tool_use）

	tool := ensureCCPendingToolCall(state, idx)
	if tool.Closed {
		return events
	}

	if toolCall.ID != "" {
		tool.CallID = toolCall.ID
	} else if tool.CallID == "" {
		tool.CallID = generateItemID()
	}
	if !tool.Announced {
		state.pendingToolCallID[idx] = tool.CallID
	}

	// FORK-ANCHOR: cc-anthropic-bridge-nameless-tool-drop-stream（二开：空白 name 不算 NameSeen，避免产出空白 name 的 tool_use 块）
	if name := toolCall.Function.Name; strings.TrimSpace(name) != "" {
		tool.Name = name
		tool.NameSeen = true
		state.toolName[idx] = tool.Name
	}

	events = append(events, flushCCAnthropicToolBlocks(state, false)...)

	if toolCall.Function.Arguments != "" {
		if state.activeToolIdx != nil && *state.activeToolIdx == idx && tool.Announced {
			blockIdx := state.toolBlockIndex[idx]
			if state.ContentBlockOpen && blockIdx == state.ContentBlockIndex {
				state.CurrentToolHadDelta = true
			}
			events = append(events, AnthropicStreamEvent{
				Type:  "content_block_delta",
				Index: &blockIdx,
				Delta: &AnthropicDelta{
					Type:        "input_json_delta",
					PartialJSON: toolCall.Function.Arguments,
				},
			})
		} else {
			_, _ = tool.ArgsBuffer.WriteString(toolCall.Function.Arguments)
			buffer := state.pendingToolArgs[idx]
			if buffer == nil {
				buffer = &strings.Builder{}
				state.pendingToolArgs[idx] = buffer
			}
			_, _ = buffer.WriteString(toolCall.Function.Arguments)
		}
	}

	return events
}

// announceCCAnthropicToolBlock assigns the next Anthropic block index to the
// tool, emits its content_block_start, and flushes any argument fragments
// buffered while the announcement was deferred or queued.
func announceCCAnthropicToolBlock(state *ChatCompletionsToAnthropicStreamState, idx int, callID, name string) []AnthropicStreamEvent {
	tool := ensureCCPendingToolCall(state, idx)
	// FORK-ANCHOR: cc-anthropic-bridge-tool-use-flag-on-announce（二开：实际发出 tool_use 块时才置 HasToolCall，供 stop_reason 判定）
	state.HasToolCall = true
	blockIdx := state.ContentBlockIndex
	state.toolBlockIndex[idx] = blockIdx
	state.toolAnnounced[idx] = true
	state.toolName[idx] = name
	state.CurrentToolName = name
	state.CurrentToolHadDelta = false
	state.ContentBlockOpen = true
	state.CurrentBlockType = "tool_use"
	activeIdx := idx
	state.activeToolIdx = &activeIdx
	tool.Announced = true
	delete(state.pendingToolCallID, idx)

	events := []AnthropicStreamEvent{{
		Type:  "content_block_start",
		Index: &blockIdx,
		ContentBlock: &AnthropicContentBlock{
			Type: "tool_use",
			// FORK-ANCHOR: anthropic-tool-use-id-fallback-cc-stream-announce（二开：流式 announce 统一走空 id 兜底）
			ID:    anthropicToolUseID(callID),
			Name:  name,
			Input: json.RawMessage("{}"),
		},
	}}
	if tool.ArgsBuffer.Len() > 0 {
		pending := tool.ArgsBuffer.String()
		tool.ArgsBuffer.Reset()
		delete(state.pendingToolArgs, idx)
		state.CurrentToolHadDelta = true
		events = append(events, AnthropicStreamEvent{
			Type:  "content_block_delta",
			Index: &blockIdx,
			Delta: &AnthropicDelta{
				Type:        "input_json_delta",
				PartialJSON: pending,
			},
		})
	}
	return events
}

// ccAnthropicDelta emits a content_block_delta on the current block.
func ccAnthropicDelta(state *ChatCompletionsToAnthropicStreamState, delta *AnthropicDelta) []AnthropicStreamEvent {
	if !state.ContentBlockOpen {
		return nil
	}
	// FORK-ANCHOR: cc-anthropic-bridge-thinking-signature-backfill-stream
	// 记录当前 thinking 块已带签名（只补空、不覆盖已有签名）。
	if delta != nil && delta.Type == "signature_delta" && state.CurrentBlockType == "thinking" {
		state.currentThinkingSigned = true
	}
	idx := state.ContentBlockIndex
	return []AnthropicStreamEvent{{
		Type:  "content_block_delta",
		Index: &idx,
		Delta: delta,
	}}
}

// closeCCAnthropicBlockIfOpen closes the current block only if it matches the
// given type (used to close a thinking block before opening text/tool).
func closeCCAnthropicBlockIfOpen(state *ChatCompletionsToAnthropicStreamState, blockType string) []AnthropicStreamEvent {
	if !state.ContentBlockOpen || state.CurrentBlockType != blockType {
		return nil
	}
	return closeCCAnthropicBlock(state)
}

// closeCCAnthropicBlock closes the currently open content block. A tool_use
// block that streamed no argument delta gets a final input_json_delta "{}"
// first — the double-conversion path normalizes empty tool arguments to "{}",
// and some clients assemble tool input exclusively from deltas.
func closeCCAnthropicBlock(state *ChatCompletionsToAnthropicStreamState) []AnthropicStreamEvent {
	if !state.ContentBlockOpen {
		return nil
	}
	idx := state.ContentBlockIndex
	var events []AnthropicStreamEvent
	if state.CurrentBlockType == "tool_use" && !state.CurrentToolHadDelta {
		events = append(events, AnthropicStreamEvent{
			Type:  "content_block_delta",
			Index: &idx,
			Delta: &AnthropicDelta{
				Type:        "input_json_delta",
				PartialJSON: "{}",
			},
		})
	}
	// FORK-ANCHOR: cc-anthropic-bridge-thinking-signature-backfill-stream（二开：无签名 thinking 块 stop 前补发合成 signature_delta）
	// CC 上游不发签名；整块未收到过签名且有过非空白正文时补合成签名，让严格
	// 客户端保留 thinking 块回放。空正文块不补签，已有签名不覆盖。
	if state.CurrentBlockType == "thinking" && !state.currentThinkingSigned && state.currentThinkingHasText {
		events = append(events, AnthropicStreamEvent{
			Type:  "content_block_delta",
			Index: &idx,
			Delta: &AnthropicDelta{
				Type:      "signature_delta",
				Signature: ccAnthropicBridgeSyntheticThinkingSignature,
			},
		})
	}
	if state.CurrentBlockType == "tool_use" && state.activeToolIdx != nil {
		if tool := state.pendingTools[*state.activeToolIdx]; tool != nil {
			tool.Closed = true
		}
		state.activeToolIdx = nil
	}
	state.ContentBlockOpen = false
	state.ContentBlockIndex++
	state.CurrentBlockType = ""
	state.CurrentToolName = ""
	state.CurrentToolHadDelta = false
	state.currentThinkingSigned = false
	state.currentThinkingHasText = false
	return append(events, AnthropicStreamEvent{
		Type:  "content_block_stop",
		Index: &idx,
	})
}

// ccFinishReasonToAnthropicStopReason maps a Chat Completions finish_reason
// (captured during streaming) to an Anthropic stop_reason for message_delta.
func ccFinishReasonToAnthropicStopReason(reason string, hasToolCall bool) string {
	switch reason {
	case "length":
		return "max_tokens"
	// FORK-ANCHOR: cc-anthropic-bridge-content-filter-refusal-stream（二开：content_filter 统一映射为 Anthropic refusal）
	case "content_filter":
		return "refusal"
	case "tool_calls":
		// FORK-ANCHOR: cc-anthropic-bridge-tool-calls-requires-tool-block（二开：只有实际发出 tool_use 块时才返回 tool_use）
		if hasToolCall {
			return "tool_use"
		}
		return "end_turn"
	case "stop":
		if hasToolCall {
			return "tool_use"
		}
		return "end_turn"
	default:
		if hasToolCall {
			return "tool_use"
		}
		return "end_turn"
	}
}
