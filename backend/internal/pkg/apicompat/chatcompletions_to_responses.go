package apicompat

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
)

type chatMessageContent struct {
	Text  *string
	Parts []ChatContentPart
}

// ChatCompletionsToResponses converts a Chat Completions request into a
// Responses API request. The upstream always streams, so Stream is forced to
// true. store is always false and reasoning.encrypted_content is always
// included so that the response translator has full context.
func ChatCompletionsToResponses(req *ChatCompletionsRequest) (*ResponsesRequest, error) {
	return ChatCompletionsToResponsesWithMinOutputTokens(req, DefaultMinMaxOutputTokens)
}

// ChatCompletionsToResponsesWithMinOutputTokens converts a Chat Completions
// request using the supplied max_output_tokens floor.
func ChatCompletionsToResponsesWithMinOutputTokens(req *ChatCompletionsRequest, minOutputTokens int) (*ResponsesRequest, error) {
	if err := openai.ValidateGPT61ReasoningEffort(req.Model, req.ReasoningEffort); err != nil {
		return nil, err
	}
	input, err := convertChatMessagesToResponsesInput(req.Messages)
	if err != nil {
		return nil, err
	}

	inputJSON, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}

	out := &ResponsesRequest{
		Model:              req.Model,
		Instructions:       req.Instructions,
		Input:              inputJSON,
		Stream:             true, // upstream always streams
		Include:            []string{"reasoning.encrypted_content"},
		ServiceTier:        req.ServiceTier,
		PromptCacheOptions: req.PromptCacheOptions,
		ParallelToolCalls:  req.ParallelToolCalls,
	}

	// FORK-ANCHOR: anthropic-stop-sequences-responses-mapping（Chat stop →
	// Responses 透传，最终由 Anthropic 转换写 stop_sequences 或在降级时原样回传；
	// 客户端显式传 null 时视为未指定，不写出 stop 键）
	if stop := bytes.TrimSpace(req.Stop); len(stop) > 0 && !bytes.Equal(stop, []byte("null")) {
		out.Stop = stop
	}

	// Reasoning models (gpt-5.x) do not accept sampling parameters.
	// See isReasoningModel in anthropic_to_responses.go.
	if !isReasoningModel(req.Model) || (openai.IsGPT6SolOrLunaModelSpelling(req.Model) && req.ReasoningEffort == "none") {
		out.Temperature = req.Temperature
		out.TopP = req.TopP
	}

	storeFalse := false
	out.Store = &storeFalse

	// max_tokens / max_completion_tokens → max_output_tokens, prefer max_completion_tokens
	maxTokens := 0
	if req.MaxTokens != nil {
		maxTokens = *req.MaxTokens
	}
	if req.MaxCompletionTokens != nil {
		maxTokens = *req.MaxCompletionTokens
	}
	if maxTokens > 0 {
		v := maxTokens
		if v < minOutputTokens {
			v = minOutputTokens
		}
		out.MaxOutputTokens = &v
	}

	// reasoning_effort → reasoning.effort + reasoning.summary="auto"
	if req.ReasoningEffort != "" {
		out.Reasoning = &ResponsesReasoning{
			Effort:  req.ReasoningEffort,
			Summary: "auto",
		}
	}

	if format := chatResponseFormatToResponsesTextFormat(req.ResponseFormat); len(format) > 0 {
		if out.Text == nil {
			out.Text = &ResponsesText{}
		}
		out.Text.Format = format
	}

	// tools[] and legacy functions[] → ResponsesTool[]
	if len(req.Tools) > 0 || len(req.Functions) > 0 {
		out.Tools = convertChatToolsToResponses(req.Tools, req.Functions)
	}
	if hasChatWebSearchOptions(req.WebSearchOptions) && !hasResponsesWebSearchTool(out.Tools) {
		out.Tools = append(out.Tools, ResponsesTool{Type: "web_search"})
	}

	// tool_choice: strings and Responses-shaped objects pass through; a named
	// Chat choice nests the name under "function" and must be flattened.
	// Legacy function_call needs mapping.
	if len(req.ToolChoice) > 0 {
		out.ToolChoice = convertChatToolChoiceToResponses(req.ToolChoice)
	} else if len(req.FunctionCall) > 0 {
		tc, err := convertChatFunctionCallToToolChoice(req.FunctionCall)
		if err != nil {
			return nil, fmt.Errorf("convert function_call: %w", err)
		}
		out.ToolChoice = tc
	}

	return out, nil
}

// convertChatMessagesToResponsesInput converts the Chat Completions messages
// array into a Responses API input items array.
func convertChatMessagesToResponsesInput(msgs []ChatMessage) ([]ResponsesInputItem, error) {
	var out []ResponsesInputItem
	callIDs := legacyFunctionCallIDs{msgs: msgs}
	for _, m := range msgs {
		switch {
		case m.Role == "assistant" && m.FunctionCall != nil && len(m.ToolCalls) == 0:
			m.ToolCalls = []ChatToolCall{{
				ID:       callIDs.assign(m.FunctionCall.Name),
				Type:     "function",
				Function: *m.FunctionCall,
			}}
		case m.Role == "assistant":
			// Modern tool_calls may reach the gateway without an id (hand-built
			// or replayed history). The Responses API pairs function_call and
			// function_call_output by call_id, so an id-less call gets a
			// deterministic id and is queued for its result in call order.
			for i := range m.ToolCalls {
				if m.ToolCalls[i].ID == "" {
					m.ToolCalls[i].ID = callIDs.assign(m.ToolCalls[i].Function.Name)
					continue
				}
				callIDs.register(m.ToolCalls[i].Function.Name, m.ToolCalls[i].ID)
			}
		case m.Role == "function":
			// FORK-ANCHOR: tool-result-claim-explicit-id（二开：显式带 tool_call_id 的结果也要标记已领取，
			// 避免后续缺失 id 的 tool 结果复用同一个 call_id）
			if m.ToolCallID == "" {
				m.ToolCallID = callIDs.claim(m.Name)
			} else {
				callIDs.markClaimed(m.ToolCallID)
			}
		case m.Role == "tool":
			// FORK-ANCHOR: tool-result-claim-explicit-id（二开：显式 tool_call_id 的结果先标记已领取，
			// 缺失 id 的 tool 结果只能领取下一个未应答的调用）
			if m.ToolCallID == "" {
				// A tool result without tool_call_id is paired by name first and by
				// call order otherwise, mirroring the legacy function path.
				m.ToolCallID = callIDs.claimTool(m.Name)
			} else {
				callIDs.markClaimed(m.ToolCallID)
			}
		}
		items, err := chatMessageToResponsesItems(m)
		if err != nil {
			return nil, err
		}
		out = append(out, items...)
	}
	return out, nil
}

// legacyFunctionCallIDs assigns and pairs call IDs for replayed history. It
// serves both legacy function calling (function_call / role=function, which
// carries no IDs at all and refers to a call only by name) and modern
// tool_calls that arrive without an id (paired by call order). The Responses
// API pairs function_call and function_call_output by call_id, while the Chat
// protocol may omit both sides of that pairing. IDs follow message order, so a
// replayed history converts to the same input, and skip IDs already used by
// tool_calls in the same conversation.
type legacyFunctionCallIDs struct {
	msgs    []ChatMessage
	used    map[string]bool
	next    int
	pending map[string][]string
	order   []string
	claimed map[string]bool
}

func (ids *legacyFunctionCallIDs) init() {
	if ids.used != nil {
		return
	}
	ids.used = make(map[string]bool)
	ids.pending = make(map[string][]string)
	ids.claimed = make(map[string]bool)
	for _, m := range ids.msgs {
		for _, tc := range m.ToolCalls {
			if tc.ID != "" {
				ids.used[tc.ID] = true
			}
		}
		if m.ToolCallID != "" {
			ids.used[m.ToolCallID] = true
		}
	}
}

// assign returns a new call ID for a call without one and queues it for the
// next result with the same function name.
func (ids *legacyFunctionCallIDs) assign(name string) string {
	ids.init()
	var id string
	for {
		ids.next++
		id = fmt.Sprintf("call_legacy_%d", ids.next)
		if !ids.used[id] {
			break
		}
	}
	ids.register(name, id)
	return id
}

// register queues an existing call ID under name so a result that lost its
// tool_call_id can claim it. It does not change the call's own ID.
func (ids *legacyFunctionCallIDs) register(name, id string) {
	ids.init()
	ids.used[id] = true
	ids.pending[name] = append(ids.pending[name], id)
	ids.order = append(ids.order, id)
}

// claim returns the oldest unanswered call ID for name, or "" when no call
// with that name precedes the result.
func (ids *legacyFunctionCallIDs) claim(name string) string {
	ids.init()
	for len(ids.pending[name]) > 0 {
		id := ids.pending[name][0]
		ids.pending[name] = ids.pending[name][1:]
		if ids.claimed[id] {
			continue
		}
		ids.claimed[id] = true
		return id
	}
	return ""
}

// markClaimed marks an explicit call ID as already answered so a later result
// that lost its tool_call_id cannot claim it again.
// FORK-ANCHOR: tool-result-claim-explicit-id
func (ids *legacyFunctionCallIDs) markClaimed(id string) {
	if id == "" {
		return
	}
	ids.init()
	ids.claimed[id] = true
}

// claimTool returns the oldest unanswered call ID for name, falling back to the
// oldest unanswered call of any name. Standard Chat tool results carry no tool
// name, so call order is the only pairing signal left when tool_call_id is
// empty.
func (ids *legacyFunctionCallIDs) claimTool(name string) string {
	ids.init()
	if id := ids.claim(name); id != "" {
		return id
	}
	for len(ids.order) > 0 {
		id := ids.order[0]
		ids.order = ids.order[1:]
		if ids.claimed[id] {
			continue
		}
		ids.claimed[id] = true
		return id
	}
	return ""
}

// chatMessageToResponsesItems converts a single ChatMessage into one or more
// ResponsesInputItem values.
func chatMessageToResponsesItems(m ChatMessage) ([]ResponsesInputItem, error) {
	switch m.Role {
	case "system", "developer":
		return chatSystemToResponses(m)
	case "user":
		return chatUserToResponses(m)
	case "assistant":
		return chatAssistantToResponses(m)
	case "tool":
		return chatToolToResponses(m)
	case "function":
		return chatFunctionToResponses(m)
	default:
		return chatUserToResponses(m)
	}
}

// chatSystemToResponses converts a system or developer message, keeping its
// role: the Responses API accepts both, and developer must not be demoted to
// a user turn.
func chatSystemToResponses(m ChatMessage) ([]ResponsesInputItem, error) {
	parsed, err := parseChatMessageContent(m.Content)
	if err != nil {
		return nil, err
	}
	content, err := marshalChatInputContent(parsed)
	if err != nil {
		return nil, err
	}
	return []ResponsesInputItem{{Type: "message", Role: m.Role, Content: content}}, nil
}

// chatUserToResponses converts a user message, handling both plain strings and
// multi-modal content arrays.
func chatUserToResponses(m ChatMessage) ([]ResponsesInputItem, error) {
	parsed, err := parseChatMessageContent(m.Content)
	if err != nil {
		return nil, fmt.Errorf("parse user content: %w", err)
	}
	content, err := marshalChatInputContent(parsed)
	if err != nil {
		return nil, err
	}
	return []ResponsesInputItem{{Type: "message", Role: "user", Content: content}}, nil
}

// chatAssistantToResponses converts an assistant message. If there is both
// text content and tool_calls, the text is emitted as an assistant message
// first, then each tool_call becomes a function_call item. If the content is
// empty/nil and there are tool_calls, only function_call items are emitted.
func chatAssistantToResponses(m ChatMessage) ([]ResponsesInputItem, error) {
	var items []ResponsesInputItem

	var text, reasoning string
	if len(m.Content) > 0 {
		var err error
		text, reasoning, err = parseAssistantContent(m.Content)
		if err != nil {
			return nil, err
		}
	}
	// FORK-ANCHOR: cc-reasoning-alias-request-read (二开：请求方向 assistant 推理统一走 reasoningText()，兼容 reasoning 别名回传)
	if msgReasoning := m.reasoningText(); msgReasoning != "" {
		if reasoning != "" {
			reasoning = msgReasoning + "\n" + reasoning
		} else {
			reasoning = msgReasoning
		}
	}

	// FORK-ANCHOR: reasoning-input-item (二开：reasoning 改走标准 reasoning 输入项，不再内联 <thinking> 文本)
	// 旧做法把 reasoning 包成 <thinking>…</thinking> 拼进 output_text，上游模型会模仿该格式
	// 并把它回显到正文。改成 {"type":"reasoning","summary":[...]}，与 responsesInputToChatMessages
	// 的读取侧往返对称；上游要求 reasoning 项带 summary 字段，缺失会报 400。
	if reasoning != "" {
		items = append(items, ResponsesInputItem{
			Type:    "reasoning",
			Summary: &[]ResponsesSummary{{Type: "summary_text", Text: reasoning}},
		})
	}

	// Emit assistant message with output_text if content is non-empty.
	if text != "" {
		parts := []ResponsesContentPart{{Type: "output_text", Text: text}}
		partsJSON, err := json.Marshal(parts)
		if err != nil {
			return nil, err
		}
		items = append(items, ResponsesInputItem{Type: "message", Role: "assistant", Content: partsJSON})
	}

	// Emit one function_call item per tool_call.
	for _, tc := range m.ToolCalls {
		items = append(items, ResponsesInputItem{
			Type:      "function_call",
			CallID:    tc.ID,
			Name:      tc.Function.Name,
			Arguments: chatToolArguments(tc.Function.Arguments),
		})
	}

	return items, nil
}

// chatToolArguments returns a legal JSON arguments string for a replayed
// function_call.
//
// The upstream Responses API rejects arguments that are not valid JSON, while
// Chat clients may store them verbatim in history. Compatibility rules:
//   - an empty string becomes "{}" (the upstream default for no arguments);
//   - arguments that already parse as JSON are returned byte-for-byte
//     unchanged, never re-serialized, so key order and formatting survive a
//     replay;
//   - a JSON null parses but is not a usable argument object, so it follows the
//     repair path;
//   - invalid JSON is repaired conservatively only when closing unterminated
//     structures (or dropping trailing junk after a complete value) yields
//     valid JSON;
//   - anything still invalid is wrapped as {"input":"<original>"}: the text is
//     kept visible to the model instead of being sent as malformed JSON.
func chatToolArguments(args string) string {
	if args == "" {
		return "{}"
	}
	if json.Valid([]byte(args)) && strings.TrimSpace(args) != "null" {
		return args
	}
	if repaired, ok := repairTruncatedToolArguments(args); ok {
		return repaired
	}
	return wrapToolArguments(args)
}

// wrapToolArguments keeps an unusable arguments string as the "input" field of
// a valid JSON object.
func wrapToolArguments(args string) string {
	wrapped, err := json.Marshal(struct {
		Input string `json:"input"`
	}{Input: args})
	if err != nil {
		return "{}"
	}
	return string(wrapped)
}

// repairTruncatedToolArguments turns a malformed history arguments string into
// valid JSON by closing unterminated structures, or by cutting trailing junk
// after a complete value. It reports false unless the repaired text is
// provably valid JSON: brackets must close in order, an open string may only be
// closed when it does not end on a dangling backslash, and truncation only
// keeps the last complete value.
func repairTruncatedToolArguments(raw string) (string, bool) {
	src := strings.TrimSpace(raw)
	if src == "" {
		return "", false
	}

	var stack []byte
	inString := false
	escaped := false
	opened := false
	lastBalanced := -1
	for i := 0; i < len(src); i++ {
		c := src[i]
		if inString {
			if escaped {
				escaped = false
				continue
			}
			switch c {
			case '\\':
				escaped = true
			case '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{':
			opened = true
			stack = append(stack, '}')
		case '[':
			opened = true
			stack = append(stack, ']')
		case '}', ']':
			if len(stack) == 0 || stack[len(stack)-1] != c {
				if opened && lastBalanced > 0 {
					return trimToolArgumentsTail(src[:lastBalanced])
				}
				return "", false
			}
			stack = stack[:len(stack)-1]
			if len(stack) == 0 {
				lastBalanced = i + 1
			}
		}
	}

	if !opened {
		return "", false
	}
	if inString {
		if escaped {
			return "", false
		}
		src += `"`
	}
	if len(stack) == 0 {
		return trimToolArgumentsTail(src[:lastBalanced])
	}
	for i := len(stack) - 1; i >= 0; i-- {
		src += string(stack[i])
	}
	if !json.Valid([]byte(src)) {
		return "", false
	}
	return src, true
}

func trimToolArgumentsTail(candidate string) (string, bool) {
	candidate = strings.TrimSpace(candidate)
	if candidate == "" || !json.Valid([]byte(candidate)) {
		return "", false
	}
	return candidate, true
}

// parseAssistantContent splits assistant content into visible text and reasoning.
//
// Supported formats:
//   - JSON string → text
//   - JSON array of typed parts → "text" parts become text; "thinking"/"reasoning"
//     parts become reasoning, which the caller replays as a standard reasoning item.
func parseAssistantContent(raw json.RawMessage) (string, string, error) {
	// FORK-ANCHOR: assistant-content-split (二开：assistant 内容拆成正文与推理两路)
	if len(raw) == 0 {
		return "", "", nil
	}

	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s, "", nil
	}

	var parts []map[string]any
	if err := json.Unmarshal(raw, &parts); err != nil {
		// Keep compatibility with prior behavior: unsupported assistant content
		// formats are ignored instead of failing the whole request conversion.
		return "", "", nil
	}

	var textBuilder, reasoningBuilder strings.Builder
	write := func(b *strings.Builder, v string, separate bool) error {
		if v == "" {
			return nil
		}
		if separate && b.Len() > 0 {
			if _, err := b.WriteString("\n"); err != nil {
				return err
			}
		}
		_, err := b.WriteString(v)
		return err
	}
	for _, p := range parts {
		typ, _ := p["type"].(string)
		partText, _ := p["text"].(string)
		thinking, _ := p["thinking"].(string)

		switch typ {
		case "thinking", "reasoning":
			v := thinking
			if v == "" {
				v = partText
			}
			if err := write(&reasoningBuilder, v, true); err != nil {
				return "", "", err
			}
		default:
			if err := write(&textBuilder, partText, false); err != nil {
				return "", "", err
			}
		}
	}

	return textBuilder.String(), reasoningBuilder.String(), nil
}

// chatToolToResponses converts a tool result message (role=tool) into a
// function_call_output item. ToolCallID is either the client's own ID or one
// claimed from the matching call when the message lost it (see
// legacyFunctionCallIDs.claimTool).
func chatToolToResponses(m ChatMessage) ([]ResponsesInputItem, error) {
	output, outputRaw, err := chatToolResultOutput(m.Content)
	if err != nil {
		return nil, err
	}
	if output == "" && len(outputRaw) == 0 {
		output = "(empty)"
	}
	return []ResponsesInputItem{{
		Type:      "function_call_output",
		CallID:    m.ToolCallID,
		Output:    output,
		outputRaw: outputRaw,
	}}, nil
}

// chatFunctionToResponses converts a legacy function result message
// (role=function) into a function_call_output item. ToolCallID holds the ID
// assigned to the matching legacy call (see legacyFunctionCallIDs); without a
// matching call the Name field is used as call_id.
func chatFunctionToResponses(m ChatMessage) ([]ResponsesInputItem, error) {
	output, outputRaw, err := chatToolResultOutput(m.Content)
	if err != nil {
		return nil, err
	}
	if output == "" && len(outputRaw) == 0 {
		output = "(empty)"
	}
	callID := m.ToolCallID
	if callID == "" {
		callID = m.Name
	}
	return []ResponsesInputItem{{
		Type:      "function_call_output",
		CallID:    callID,
		Output:    output,
		outputRaw: outputRaw,
	}}, nil
}

// chatToolResultOutput converts the content of a tool result into the
// function_call_output payload. Plain text and text-only parts stay a string,
// which is the shape clients send in practice. A parts array that carries media
// (image_url) becomes a Responses output content array: flattening it to text
// would drop the image and leave the model with "(empty)" or text only.
func chatToolResultOutput(content json.RawMessage) (string, json.RawMessage, error) {
	parsed, err := parseChatMessageContent(content)
	if err != nil {
		return "", nil, err
	}
	if parsed.Text != nil {
		return *parsed.Text, nil, nil
	}
	parts := chatToolOutputParts(parsed.Parts)
	for _, p := range parts {
		if p.Type == "input_text" {
			continue
		}
		raw, err := json.Marshal(parts)
		if err != nil {
			return "", nil, err
		}
		// Output keeps a text view for consumers that only read the string
		// field. MarshalJSON prefers outputRaw, so the wire value is the array.
		return flattenChatContentParts(parsed.Parts), raw, nil
	}
	return flattenChatContentParts(parsed.Parts), nil, nil
}

// chatToolOutputParts maps Chat tool-result content parts to Responses content
// parts. Text, image and file parts survive: the Responses output array accepts
// input_text, input_image and input_file, while audio parts have no tool_result
// equivalent. Images without a usable URL or file_id are dropped so no invalid
// part is emitted. 二开：新增 file 分片支持（document 块转成 input_file）。
func chatToolOutputParts(parts []ChatContentPart) []ResponsesContentPart {
	var out []ResponsesContentPart
	for _, p := range parts {
		switch p.Type {
		case "text":
			if p.Text != "" {
				out = append(out, ResponsesContentPart{Type: "input_text", Text: p.Text})
			}
		case "image_url":
			if p.ImageURL == nil {
				continue
			}
			// FORK-ANCHOR: chat-image-file-id-bridge（二开：image_url 分片支持 file_id，映射为 Responses input_image.file_id）
			if p.ImageURL.URL != "" && !isEmptyBase64DataURI(p.ImageURL.URL) {
				out = append(out, ResponsesContentPart{Type: "input_image", ImageURL: p.ImageURL.URL})
			} else if p.ImageURL.FileID != "" {
				out = append(out, ResponsesContentPart{Type: "input_image", FileID: p.ImageURL.FileID})
			}
		case "file":
			// FORK-ANCHOR: chat-tool-output-file-part（二开：工具结果里的 document 转出的 file 分片映射为 input_file）
			if p.File != nil && (p.File.FileData != "" || p.File.FileID != "") {
				out = append(out, ResponsesContentPart{
					Type:     "input_file",
					Filename: p.File.Filename,
					FileData: p.File.FileData,
					FileID:   p.File.FileID,
				})
			}
		}
	}
	return out
}

func parseChatMessageContent(raw json.RawMessage) (chatMessageContent, error) {
	if len(raw) == 0 {
		return chatMessageContent{Text: stringPtr("")}, nil
	}

	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return chatMessageContent{Text: &s}, nil
	}

	var parts []ChatContentPart
	if err := json.Unmarshal(raw, &parts); err == nil {
		return chatMessageContent{Parts: parts}, nil
	}

	return chatMessageContent{}, fmt.Errorf("parse content as string or parts array")
}

func marshalChatInputContent(content chatMessageContent) (json.RawMessage, error) {
	if content.Text != nil {
		return json.Marshal(*content.Text)
	}
	parts := convertChatContentPartsToResponses(content.Parts)
	if len(parts) == 0 {
		// A nil slice marshals to JSON null, which the upstream Responses API
		// rejects ("expected an array of objects or string, but got null").
		// Fall back to an empty string when no usable parts remain.
		return json.Marshal("")
	}
	return json.Marshal(parts)
}

func convertChatContentPartsToResponses(parts []ChatContentPart) []ResponsesContentPart {
	var responseParts []ResponsesContentPart
	for _, p := range parts {
		switch p.Type {
		case "text":
			if p.Text != "" || len(p.PromptCacheBreakpoint) > 0 {
				responseParts = append(responseParts, ResponsesContentPart{
					PromptCacheBreakpoint: p.PromptCacheBreakpoint,
					Type:                  "input_text",
					Text:                  p.Text,
				})
			}
		case "image_url":
			if p.ImageURL == nil {
				continue
			}
			// FORK-ANCHOR: chat-image-file-id-bridge（二开：image_url 分片支持 file_id，映射为 Responses input_image.file_id）
			switch {
			case p.ImageURL.URL != "" && !isEmptyBase64DataURI(p.ImageURL.URL):
				responseParts = append(responseParts, ResponsesContentPart{
					PromptCacheBreakpoint: p.PromptCacheBreakpoint,
					Type:                  "input_image",
					ImageURL:              p.ImageURL.URL,
				})
			case p.ImageURL.FileID != "":
				responseParts = append(responseParts, ResponsesContentPart{
					PromptCacheBreakpoint: p.PromptCacheBreakpoint,
					Type:                  "input_image",
					FileID:                p.ImageURL.FileID,
				})
			}
		case "file":
			if p.File != nil && (p.File.FileData != "" || p.File.FileID != "") {
				responseParts = append(responseParts, ResponsesContentPart{
					PromptCacheBreakpoint: p.PromptCacheBreakpoint,
					Type:                  "input_file",
					Filename:              p.File.Filename,
					FileData:              p.File.FileData,
					FileID:                p.File.FileID,
				})
			}
		case "input_audio":
			// FORK-ANCHOR: chat-input-audio-bridge
			// OpenAI 的 input_audio 在 Responses 协议里没有对应类型。音频输入目前
			// 只在 Gemini/Antigravity 链路可用，而该链路会把带 audio/* MIME 的
			// data URI 作为 inline data 下发，因此这里转成 input_image 保留载荷，
			// 避免静默丢弃（issue #7859）。
			if p.InputAudio != nil && strings.TrimSpace(p.InputAudio.Data) != "" {
				format := strings.ToLower(strings.TrimSpace(p.InputAudio.Format))
				if format == "" {
					format = "wav"
				}
				responseParts = append(responseParts, ResponsesContentPart{
					PromptCacheBreakpoint: p.PromptCacheBreakpoint,
					Type:                  "input_image",
					ImageURL:              "data:audio/" + format + ";base64," + p.InputAudio.Data,
				})
			}
		}
	}
	return responseParts
}

func isEmptyBase64DataURI(raw string) bool {
	if !strings.HasPrefix(raw, "data:") {
		return false
	}
	rest := strings.TrimPrefix(raw, "data:")
	semicolonIdx := strings.Index(rest, ";")
	if semicolonIdx < 0 {
		return false
	}
	rest = rest[semicolonIdx+1:]
	if !strings.HasPrefix(rest, "base64,") {
		return false
	}
	return strings.TrimSpace(strings.TrimPrefix(rest, "base64,")) == ""
}

func flattenChatContentParts(parts []ChatContentPart) string {
	var textParts []string
	for _, p := range parts {
		if p.Type == "text" && p.Text != "" {
			textParts = append(textParts, p.Text)
		}
	}
	return strings.Join(textParts, "")
}

func stringPtr(s string) *string {
	return &s
}

// convertChatToolsToResponses maps Chat Completions tool definitions and legacy
// function definitions to Responses API tool definitions.
func convertChatToolsToResponses(tools []ChatTool, functions []ChatFunction) []ResponsesTool {
	var out []ResponsesTool

	for _, t := range tools {
		toolType := strings.ToLower(strings.TrimSpace(t.Type))
		if toolType == "x_search" {
			out = append(out, ResponsesTool{
				Type:                     "x_search",
				AllowedXHandles:          t.AllowedXHandles,
				ExcludedXHandles:         t.ExcludedXHandles,
				FromDate:                 t.FromDate,
				ToDate:                   t.ToDate,
				EnableImageUnderstanding: t.EnableImageUnderstanding,
				EnableVideoUnderstanding: t.EnableVideoUnderstanding,
			})
			continue
		}
		if strings.HasPrefix(toolType, "web_search") || toolType == "google_search" || toolType == "code_execution" {
			if strings.HasPrefix(toolType, "web_search") || toolType == "google_search" {
				out = append(out, ResponsesTool{Type: "web_search"})
			} else {
				out = append(out, ResponsesTool{Type: toolType})
			}
			continue
		}
		if t.Type != "function" || t.Function == nil {
			continue
		}
		rt := ResponsesTool{
			Type:        "function",
			Name:        t.Function.Name,
			Description: t.Function.Description,
			Parameters:  t.Function.Parameters,
			Strict:      defaultStrictFalse(t.Function.Strict),
		}
		out = append(out, rt)
	}

	// Legacy functions[] are treated as function-type tools.
	for _, f := range functions {
		rt := ResponsesTool{
			Type:        "function",
			Name:        f.Name,
			Description: f.Description,
			Parameters:  f.Parameters,
			Strict:      defaultStrictFalse(f.Strict),
		}
		out = append(out, rt)
	}

	return out
}

func hasChatWebSearchOptions(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	return len(trimmed) > 0 && trimmed != "null" && strings.HasPrefix(trimmed, "{")
}

func hasResponsesWebSearchTool(tools []ResponsesTool) bool {
	for _, t := range tools {
		toolType := strings.ToLower(strings.TrimSpace(t.Type))
		if strings.HasPrefix(toolType, "web_search") || toolType == "google_search" {
			return true
		}
	}
	return false
}

func defaultStrictFalse(src *bool) *bool {
	if src == nil {
		value := false
		return &value
	}
	return src
}

// convertChatToolChoiceToResponses maps a Chat Completions tool_choice to the
// Responses API shape.
//
//	{"type":"function","function":{"name":"X"}} → {"type":"function","name":"X"}
//
// Strings ("auto", "none", "required") and objects that already use the
// Responses shape are returned unchanged.
func convertChatToolChoiceToResponses(raw json.RawMessage) json.RawMessage {
	var choice struct {
		Type     string `json:"type"`
		Function *struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if err := json.Unmarshal(raw, &choice); err != nil || choice.Type != "function" || choice.Function == nil {
		return raw
	}
	name := strings.TrimSpace(choice.Function.Name)
	if name == "" {
		return raw
	}
	flat, err := json.Marshal(map[string]string{"type": "function", "name": name})
	if err != nil {
		return raw
	}
	return flat
}

// convertChatFunctionCallToToolChoice maps the legacy function_call field to a
// Responses API tool_choice value.
//
//	"auto" → "auto"
//	"none" → "none"
//	{"name":"X"} → {"type":"function","name":"X"}
func convertChatFunctionCallToToolChoice(raw json.RawMessage) (json.RawMessage, error) {
	// Try string first ("auto", "none", etc.) — pass through as-is.
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return json.Marshal(s)
	}

	// Object form: {"name":"X"}
	var obj struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{
		"type": "function",
		"name": obj.Name,
	})
}
