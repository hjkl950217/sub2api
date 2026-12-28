package apicompat

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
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
	return ChatCompletionsToResponsesWithOptions(req, ChatCompletionsToResponsesOptions{MinOutputTokens: DefaultMinMaxOutputTokens})
}

// FORK-ANCHOR: chat-sampling-reasoning-gate（二开：导出推理模型是否接受 temperature/top_p 的判定，
// 供 legacy messages 入口复用；沿用 isGPTReasoningResponsesTarget 的供应商前缀剥离规则，避免
// openai/gpt-5.4、openai/gpt-6-astra 等前缀形态绕过推理模型门控）
// ChatSamplingParamsAllowed reports whether model accepts sampling parameters.
func ChatSamplingParamsAllowed(model, reasoningEffort string) bool {
	// FORK-ANCHOR: legacy-ingress-effort-case-insensitive（二开：effort 比较统一小写去空白，
	// 客户端传 "None" 时 GPT-6 Sol/Luna 的采样参数不再被误剥）
	return !isGPTReasoningResponsesTarget(model) || (openai.IsGPT6SolOrLunaModelSpelling(model) && strings.EqualFold(strings.TrimSpace(reasoningEffort), "none"))
}

// ChatCompletionsToResponsesWithMinOutputTokens converts a Chat Completions
// request using the supplied max_output_tokens floor.
func ChatCompletionsToResponsesWithMinOutputTokens(req *ChatCompletionsRequest, minOutputTokens int) (*ResponsesRequest, error) {
	return ChatCompletionsToResponsesWithOptions(req, ChatCompletionsToResponsesOptions{MinOutputTokens: minOutputTokens})
}

// ChatCompletionsToResponsesOptions carries upstream-dependent conversion choices.
type ChatCompletionsToResponsesOptions struct {
	// MinOutputTokens is the max_output_tokens floor.
	MinOutputTokens int
	// ReplayAnthropicThinking replays anthropic-claude-v1 reasoning_details as
	// signed thinking envelopes, which only ResponsesToAnthropicRequest decodes.
	ReplayAnthropicThinking bool
}

// ChatCompletionsToResponsesWithOptions is ChatCompletionsToResponses with opts applied.
func ChatCompletionsToResponsesWithOptions(req *ChatCompletionsRequest, opts ChatCompletionsToResponsesOptions) (*ResponsesRequest, error) {
	return chatCompletionsToResponses(req, false, opts)
}

var ErrUnsupportedInputAudio = errors.New("input_audio is not supported on this conversion route")

func ChatCompletionsToResponsesForGemini(req *ChatCompletionsRequest) (*ResponsesRequest, error) {
	return ChatCompletionsToResponsesForGeminiWithMinOutputTokens(req, DefaultMinMaxOutputTokens)
}

func ChatCompletionsToResponsesForGeminiWithMinOutputTokens(req *ChatCompletionsRequest, minOutputTokens int) (*ResponsesRequest, error) {
	return chatCompletionsToResponses(req, true, ChatCompletionsToResponsesOptions{MinOutputTokens: minOutputTokens})
}

func chatCompletionsToResponses(req *ChatCompletionsRequest, allowAudio bool, opts ChatCompletionsToResponsesOptions) (*ResponsesRequest, error) {
	if req.ambiguousInputAudio {
		if !allowAudio {
			return nil, newInputAudioValidationError("duplicate input_audio message or content fields: %w", ErrUnsupportedInputAudio)
		}
		return nil, newInputAudioValidationError("invalid input_audio: duplicate message or content fields")
	}
	converted := *req
	converted.Messages = append([]ChatMessage(nil), req.Messages...)
	messageAudio := make(map[int]map[int]string)
	for index, message := range converted.Messages {
		var rawParts []json.RawMessage
		if json.Unmarshal(message.Content, &rawParts) != nil {
			continue
		}
		hasAudio, ambiguous := chatContentAudioStatus(message.Content)
		if !hasAudio {
			continue
		}
		if !allowAudio || message.Role != "user" {
			return nil, newInputAudioValidationError("%w", ErrUnsupportedInputAudio)
		}
		if ambiguous {
			return nil, newInputAudioValidationError("invalid input_audio: duplicate content fields")
		}
		if err := validateChatAudioParts(rawParts); err != nil {
			return nil, newInputAudioValidationError("invalid input_audio message content: %w", err)
		}
		var parts []ChatContentPart
		if err := json.Unmarshal(message.Content, &parts); err != nil {
			return nil, newInputAudioValidationError("invalid input_audio message content: %w", err)
		}
		changed := false
		audioParts := make(map[int]string)
		responsePartIndex := 0
		for partIndex, part := range parts {
			if part.Type != "input_audio" {
				responsePartIndex += len(convertChatContentPartsToResponses(parts[partIndex : partIndex+1]))
				continue
			}
			var audio struct {
				Data   string `json:"data"`
				Format string `json:"format"`
			}
			if err := json.Unmarshal(part.InputAudio, &audio); err != nil {
				return nil, newInputAudioValidationError("invalid input_audio: expected data and format strings")
			}
			mimeType := map[string]string{
				"wav": "audio/wav", "mp3": "audio/mpeg", "ogg": "audio/ogg",
				"flac": "audio/flac", "aac": "audio/aac", "mp4": "audio/mp4", "m4a": "audio/mp4",
			}[audio.Format]
			if mimeType == "" {
				return nil, newInputAudioValidationError("unsupported input_audio format %q", audio.Format)
			}
			decoded, err := base64.StdEncoding.Strict().DecodeString(audio.Data)
			if err != nil || len(decoded) == 0 {
				return nil, newInputAudioValidationError("invalid input_audio data: expected non-empty base64")
			}
			parts[partIndex] = ChatContentPart{
				Type: "file", PromptCacheBreakpoint: part.PromptCacheBreakpoint,
				File: &ChatFile{FileData: "data:" + mimeType + ";base64," + audio.Data},
			}
			audioParts[responsePartIndex] = parts[partIndex].File.FileData
			responsePartIndex++
			changed = true
		}
		if changed {
			content, err := json.Marshal(parts)
			if err != nil {
				return nil, err
			}
			converted.Messages[index].Content = content
			messageAudio[index] = audioParts
		}
	}
	req = &converted
	if err := openai.ValidateGPT61ReasoningEffort(req.Model, req.ReasoningEffort); err != nil {
		return nil, err
	}
	// FORK-ANCHOR: assistant-anthropic-blocks-input-items（二开：把目标模型透传到 assistant 内容解析，
	// 供 gAAAA 密文按目标模型分流）
	input, messageInputIndexes, err := convertChatMessagesToResponsesInputWithIndexes(req.Model, req.Messages, opts.ReplayAnthropicThinking)
	if err != nil {
		return nil, err
	}
	var inputAudio map[int]map[int]string
	for messageIndex := range req.Messages {
		if audioParts := messageAudio[messageIndex]; len(audioParts) > 0 {
			if inputAudio == nil {
				inputAudio = make(map[int]map[int]string)
			}
			inputAudio[messageInputIndexes[messageIndex]] = audioParts
		}
	}

	inputJSON, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}

	out := &ResponsesRequest{
		chatInputAudio:     inputAudio,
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
	// FORK-ANCHOR: chat-sampling-reasoning-gate（二开：改用共享判定，供 legacy messages 入口复用）
	if ChatSamplingParamsAllowed(req.Model, req.ReasoningEffort) {
		out.Temperature = req.Temperature
		out.TopP = req.TopP
	}

	storeFalse := false
	out.Store = &storeFalse

	// FORK-ANCHOR: chat-top-level-fields-to-responses-shared（二开：复用共享顶层字段转换，
	// 与 legacy messages 入口的非 messages 分支保持同一套规则）
	topLevel, err := ConvertChatTopLevelFieldsToResponses(req, minOutputTokens)
	if err != nil {
		return nil, err
	}
	out.MaxOutputTokens = topLevel.MaxOutputTokens
	out.Reasoning = topLevel.Reasoning
	out.Text = topLevel.Text
	out.Tools = topLevel.Tools
	out.ToolChoice = topLevel.ToolChoice

	return out, nil
}

// FORK-ANCHOR: chat-top-level-fields-to-responses-shared（二开：把 Chat 顶层字段到 Responses
// 形状的转换抽成共享能力，max_completion_tokens 优先与 128 下限、response_format→text.format、
// tools/functions/tool_choice/function_call、web_search_options→web_search 与 reasoning_effort
// 均在此统一转换）
// ChatCompletionsTopLevelConversion carries the Responses top-level fields derived
// from Chat Completions request fields. Messages/input and sampling parameters are
// intentionally left to the caller.
type ChatCompletionsTopLevelConversion struct {
	MaxOutputTokens *int
	Reasoning       *ResponsesReasoning
	Text            *ResponsesText
	Tools           []ResponsesTool
	ToolChoice      json.RawMessage
}

// ConvertChatTopLevelFieldsToResponses converts Chat Completions top-level
// generation, formatting, tool and reasoning fields to their Responses API
// shapes without touching messages/input.
func ConvertChatTopLevelFieldsToResponses(req *ChatCompletionsRequest, minOutputTokens int) (ChatCompletionsTopLevelConversion, error) {
	var out ChatCompletionsTopLevelConversion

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
		if v < opts.MinOutputTokens {
			v = opts.MinOutputTokens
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

	// FORK-ANCHOR: responses-anthropic-text-format-known-limitation（二开：已知限制交叉引用。
	// 此处写入的 ResponsesText.Format 在下游 R→M / C→M（responses_to_anthropic_request.go）
	// 被丢弃——Anthropic 无 json_schema 输出能力。裁决：文档化、不返回 400。）
	if format := chatResponseFormatToResponsesTextFormat(req.ResponseFormat); len(format) > 0 {
		out.Text = &ResponsesText{Format: format}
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
			return out, fmt.Errorf("convert function_call: %w", err)
		}
		out.ToolChoice = tc
	}

	return out, nil
}

// convertChatMessagesToResponsesInputWithIndexes converts the Chat Completions
// messages array into a Responses API input items array and records, for each
// message, the index of its first input item.
// FORK-ANCHOR: legacy-thinking-gpt-ciphertext-split（二开：传入目标模型，供 assistant thinking 密文按目标分流）
func convertChatMessagesToResponsesInputWithIndexes(model string, msgs []ChatMessage, replayAnthropicThinking bool) ([]ResponsesInputItem, []int, error) {
	var out []ResponsesInputItem
	messageInputIndexes := make([]int, len(msgs))
	callIDs := legacyFunctionCallIDs{msgs: msgs}
	for messageIndex, m := range msgs {
		messageInputIndexes[messageIndex] = len(out)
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
				if claimed := callIDs.claim(m.Name); claimed != "" {
					m.ToolCallID = claimed
				} else {
					// FORK-ANCHOR: chat-orphan-tool-result-pair（二开：无法领取前置调用的孤立 function 结果
					// 合成配对 function_call，避免产出无 call_id 或与前置调用对不上的 function_call_output）
					callID := callIDs.assignUnmatched()
					callName := strings.TrimSpace(m.Name)
					if callName == "" && m.FunctionCall != nil {
						callName = strings.TrimSpace(m.FunctionCall.Name)
					}
					out = append(out, orphanToolResultCallItem(callID, callName))
					m.ToolCallID = callID
				}
			} else {
				callIDs.markClaimed(m.ToolCallID)
			}
		case m.Role == "tool":
			// FORK-ANCHOR: tool-result-claim-explicit-id（二开：显式 tool_call_id 的结果先标记已领取，
			// 缺失 id 的 tool 结果只能领取下一个未应答的调用）
			if m.ToolCallID == "" {
				// A tool result without tool_call_id is paired by name first and by
				// call order otherwise, mirroring the legacy function path.
				if claimed := callIDs.claimTool(m.Name); claimed != "" {
					m.ToolCallID = claimed
				} else {
					// FORK-ANCHOR: chat-orphan-tool-result-pair（二开：无前置调用的孤立 tool 结果
					// 同样合成配对 function_call，保证所有 function_call_output 都有非空 call_id）
					callID := callIDs.assignUnmatched()
					out = append(out, orphanToolResultCallItem(callID, m.Name))
					m.ToolCallID = callID
				}
			} else {
				callIDs.markClaimed(m.ToolCallID)
			}
		}
		// FORK-ANCHOR: legacy-thinking-gpt-ciphertext-split（二开：向单条消息转换透传目标模型）
		items, err := chatMessageToResponsesItems(model, m, replayAnthropicThinking)
		if err != nil {
			return nil, nil, err
		}
		out = append(out, items...)
	}
	return out, messageInputIndexes, nil
}

func validateChatAudioParts(parts []json.RawMessage) error {
	for _, raw := range parts {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
			return fmt.Errorf("expected content part object")
		}
		var part ChatContentPart
		if err := json.Unmarshal(raw, &part); err != nil {
			return err
		}
		switch part.Type {
		case "input_audio":
		case "text":
			var rawText json.RawMessage
			for name, value := range fields {
				if strings.EqualFold(name, "text") {
					rawText = value
					break
				}
			}
			var text *string
			if err := json.Unmarshal(rawText, &text); err != nil || text == nil {
				return fmt.Errorf("expected text string")
			}
		case "image_url":
			if part.ImageURL == nil || part.ImageURL.URL == "" || isEmptyBase64DataURI(part.ImageURL.URL) {
				return fmt.Errorf("expected non-empty image_url")
			}
		case "file":
			if part.File == nil || (part.File.FileData == "" && part.File.FileID == "") {
				return fmt.Errorf("expected file_data or file_id")
			}
		default:
			return fmt.Errorf("unsupported content part type %q", part.Type)
		}
	}
	return nil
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
	msgs []ChatMessage
	used map[string]bool
	next int
	// FORK-ANCHOR: chat-orphan-tool-result-pair（二开：为无前置调用的孤立结果分配确定性 call_legacy_unmatched_N）
	unmatchedNext int
	pending       map[string][]string
	order         []string
	claimed       map[string]bool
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

// FORK-ANCHOR: chat-orphan-tool-result-pair（二开：为无前置调用的孤立结果分配确定性且避开已用 ID 的 call_id）
func (ids *legacyFunctionCallIDs) assignUnmatched() string {
	ids.init()
	var id string
	for {
		ids.unmatchedNext++
		id = fmt.Sprintf("call_legacy_unmatched_%d", ids.unmatchedNext)
		if !ids.used[id] {
			break
		}
	}
	ids.used[id] = true
	ids.claimed[id] = true
	return id
}

// FORK-ANCHOR: chat-orphan-tool-result-pair（二开：合成孤立结果的前置 function_call 输入项）
func orphanToolResultCallItem(callID, name string) ResponsesInputItem {
	name = strings.TrimSpace(name)
	if name == "" {
		name = "unknown_tool"
	}
	return ResponsesInputItem{
		Type:      "function_call",
		CallID:    callID,
		Name:      name,
		Arguments: "{}",
	}
}

// chatMessageToResponsesItems converts a single ChatMessage into one or more
// ResponsesInputItem values.
// FORK-ANCHOR: legacy-thinking-gpt-ciphertext-split（二开：透传目标模型到 assistant 分支）
func chatMessageToResponsesItems(model string, m ChatMessage, replayAnthropicThinking bool) ([]ResponsesInputItem, error) {
	switch m.Role {
	case "system", "developer":
		return chatSystemToResponses(m)
	case "user":
		return chatUserToResponses(m)
	case "assistant":
		// FORK-ANCHOR: legacy-thinking-gpt-ciphertext-split（二开：透传目标模型到 assistant 内容解析）
		return chatAssistantToResponses(model, m, replayAnthropicThinking)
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
// FORK-ANCHOR: legacy-thinking-gpt-ciphertext-split（二开：assistant 内容解析接收目标模型）
func chatAssistantToResponses(model string, m ChatMessage, replayAnthropicThinking bool) ([]ResponsesInputItem, error) {
	var items []ResponsesInputItem
	if replayAnthropicThinking {
		items = anthropicReasoningDetailsToResponsesItems(m.ReasoningDetails)
	}

	// FORK-ANCHOR: assistant-anthropic-blocks-input-items（二开：parseAssistantContent 返回文本、推理与结构化输入项）
	var parsed parsedAssistantContent
	if len(m.Content) > 0 {
		var err error
		parsed, err = parseAssistantContent(model, m.Content)
		if err != nil {
			return nil, err
		}
	}
	text, reasoning := parsed.text, parsed.reasoning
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
	// FORK-ANCHOR: assistant-anthropic-blocks-input-items（二开：assistant 内容里的签名 thinking /
	// redacted_thinking / Anthropic 服务端工具块转为 reasoning 与 web_search_call 输入项，避免整块丢失）
	items = append(items, parsed.items...)

	// Emit assistant message with output_text if content is non-empty.
	// FORK-ANCHOR: chat-refusal-history-input-item（二开：ChatMessage.Refusal 映射为 Responses refusal
	// 内容分片，不再随空 content 被静默丢弃）
	var parts []ResponsesContentPart
	if text != "" {
		parts = append(parts, ResponsesContentPart{Type: "output_text", Text: text})
	}
	if strings.TrimSpace(m.Refusal) != "" {
		parts = append(parts, ResponsesContentPart{Type: "refusal", Refusal: m.Refusal})
	}
	if len(parts) > 0 {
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

// FORK-ANCHOR: responses-anthropic-buffered-tool-arguments-repair（二开：非流式缓冲组装把
// content_block_start.input 与 input_json_delta 拼接出的非法 arguments 统一修复/包装成合法 JSON）
// RepairResponsesToolArguments 是 chatToolArguments 的导出包装，供 service 层的非流式
// Anthropic→Responses 缓冲组装复用：把可能非法的 arguments 修成合法 JSON（无法修复时
// 包成 {"input":"<原文>"}），保证写进 Responses function_call.arguments 的始终是合法 JSON。
func RepairResponsesToolArguments(args string) string {
	return chatToolArguments(args)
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

// parsedAssistantContent holds the Responses input items derivable from an
// assistant content array.
// FORK-ANCHOR: assistant-anthropic-blocks-input-items（二开：assistant 内容解析同时产出
// 签名 thinking 的 reasoning 项、redacted_thinking 信封与 web_search_call 项）
type parsedAssistantContent struct {
	text      string
	reasoning string
	items     []ResponsesInputItem
}

// anthropicReasoningDetailsToResponsesItems turns the anthropic-claude-v1
// reasoning.encrypted entries this bridge wrote back into the reasoning items
// that ResponsesToAnthropicRequest decodes into thinking blocks. The field is
// decoded entry by entry: a value or entry that does not decode is ignored.
func anthropicReasoningDetailsToResponsesItems(raw json.RawMessage) []ResponsesInputItem {
	var entries []json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &entries) != nil {
		return nil
	}
	var kept []ChatReasoningDetail
	for _, entry := range entries {
		var d ChatReasoningDetail
		if json.Unmarshal(entry, &d) != nil || d.Format != anthropicReasoningDetailFormat || d.Type != "reasoning.encrypted" {
			continue
		}
		if !strings.HasPrefix(d.Data, anthropicThinkingEnvelopePrefix) {
			continue
		}
		if _, err := decodeAnthropicThinking(d.Data); err != nil {
			continue
		}
		kept = append(kept, d)
	}
	sort.SliceStable(kept, func(i, j int) bool { return kept[i].Index < kept[j].Index })

	var items []ResponsesInputItem
	for _, d := range kept {
		items = append(items, ResponsesInputItem{Type: "reasoning", EncryptedContent: d.Data})
	}
	return items
}

// parseAssistantContent splits assistant content into visible text, plain
// reasoning text, and structured Responses input items.
//
// Supported formats:
//   - JSON string → text
//   - JSON array of typed parts → "text" parts become text; "thinking"/"reasoning"
//     parts become reasoning, which the caller replays as a standard reasoning item.
//   - Signed Anthropic thinking / redacted_thinking blocks become reasoning items
//     carrying the anthropic-thinking-v1 envelope so the signature survives.
//   - Anthropic server_tool_use (web_search) / web_search_tool_result pairs become
//     web_search_call items; unmappable blocks degrade to readable text.
//
// FORK-ANCHOR: assistant-anthropic-blocks-input-items（二开：解析 Anthropic thinking /
// redacted_thinking / server_tool_use / web_search_tool_result，不再整块丢弃）
func parseAssistantContent(model string, raw json.RawMessage) (parsedAssistantContent, error) {
	// FORK-ANCHOR: assistant-content-split (二开：assistant 内容拆成正文与推理两路)
	var out parsedAssistantContent
	if len(raw) == 0 {
		return out, nil
	}

	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		out.text = s
		return out, nil
	}

	var parts []map[string]any
	if err := json.Unmarshal(raw, &parts); err != nil {
		// Keep compatibility with prior behavior: unsupported assistant content
		// formats are ignored instead of failing the whole request conversion.
		return out, nil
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
	// FORK-ANCHOR: assistant-anthropic-blocks-input-items（二开：降级文本拼接闭包，未知 Anthropic 内容块降级为可读文本而不静默消失）
	// degradeText 把无法映射成结构化项的内容写成可读文本，避免整块静默消失。
	trailingDegraded := false
	writeDegraded := func(v string) error {
		if v == "" {
			return nil
		}
		if textBuilder.Len() > 0 && !strings.HasSuffix(textBuilder.String(), "\n") {
			if _, err := textBuilder.WriteString("\n"); err != nil {
				return err
			}
		}
		if _, err := textBuilder.WriteString(v); err != nil {
			return err
		}
		if _, err := textBuilder.WriteString("\n"); err != nil {
			return err
		}
		trailingDegraded = true
		return nil
	}
	pendingWebSearch := make(map[string]int)
	for i, p := range parts {
		typ, _ := p["type"].(string)
		partText, _ := p["text"].(string)
		thinking, _ := p["thinking"].(string)

		switch typ {
		case "thinking", "reasoning":
			v := thinking
			if v == "" {
				v = partText
			}
			signature, _ := p["signature"].(string)
			signature = strings.TrimSpace(signature)
			// FORK-ANCHOR: assistant-anthropic-blocks-input-items（二开：合成 thinking 签名
			// sub2api-native-thought-v1 与 ccswitch 信封不是可回放密文，不得封进 anthropic-thinking-v1 信封）
			if signature != "" &&
				signature != ccAnthropicBridgeSyntheticThinkingSignature &&
				!strings.HasPrefix(signature, "ccswitch-openai-reasoning-v1:") {
				// FORK-ANCHOR: legacy-thinking-gpt-ciphertext-split（二开：gAAAA 密文按目标模型分流，
				// 只有 GPT 推理目标才原样回放，非 GPT 目标丢弃外来密文只保留 summary）
				if strings.HasPrefix(signature, "gAAAA") {
					summary := []ResponsesSummary{}
					if v != "" {
						summary = append(summary, ResponsesSummary{Type: "summary_text", Text: v})
					}
					item := ResponsesInputItem{Type: "reasoning", Summary: &summary}
					if isGPTReasoningResponsesTarget(model) {
						item.EncryptedContent = signature
					}
					out.items = append(out.items, item)
					continue
				}
				summary := []ResponsesSummary{}
				if v != "" {
					summary = append(summary, ResponsesSummary{Type: "summary_text", Text: v})
				}
				// FORK-ANCHOR: anthropic-thinking-signature-target-matrix（二开：GPT 推理目标只回放
				// gAAAA 密文，其余外来 Anthropic 签名丢弃 encrypted_content 仅留 summary，不再封信封）
				if isForeignAnthropicSignatureForGPTTarget(model, signature) {
					out.items = append(out.items, ResponsesInputItem{Type: "reasoning", Summary: &summary})
					continue
				}
				out.items = append(out.items, ResponsesInputItem{
					Type:             "reasoning",
					EncryptedContent: encodeAnthropicThinking(AnthropicContentBlock{Type: "thinking", Thinking: v, Signature: signature}),
					Summary:          &summary,
				})
				continue
			}
			if err := write(&reasoningBuilder, v, true); err != nil {
				return parsedAssistantContent{}, err
			}
		case "refusal":
			// FORK-ANCHOR: chat-refusal-history-input-item（二开：assistant 历史里的 refusal 分片
			// 还原为纯文本，不再降级成 JSON 倾倒）
			refusal, _ := p["refusal"].(string)
			if strings.TrimSpace(refusal) != "" {
				if err := write(&textBuilder, refusal, true); err != nil {
					return parsedAssistantContent{}, err
				}
			}
		case "redacted_thinking":
			data, _ := p["data"].(string)
			if strings.TrimSpace(data) == "" {
				// FORK-ANCHOR: assistant-anthropic-blocks-input-items（二开：空 data 的
				// redacted_thinking 无可回放内容，降级为可读文本而不是静默丢弃）
				if err := writeDegraded("[redacted_thinking]"); err != nil {
					return parsedAssistantContent{}, err
				}
				continue
			}
			summary := []ResponsesSummary{}
			// FORK-ANCHOR: anthropic-thinking-signature-target-matrix（二开：GPT 推理目标不接收
			// Anthropic 信封，redacted_thinking 丢弃 encrypted_content 仅留 summary）
			if isGPTReasoningResponsesTarget(model) {
				out.items = append(out.items, ResponsesInputItem{Type: "reasoning", Summary: &summary})
				continue
			}
			out.items = append(out.items, ResponsesInputItem{
				Type:             "reasoning",
				EncryptedContent: encodeAnthropicThinking(AnthropicContentBlock{Type: "redacted_thinking", Data: data}),
				Summary:          &summary,
			})
		case "server_tool_use":
			id, _ := p["id"].(string)
			name, _ := p["name"].(string)
			if isLegacyWebSearchToolName(name) {
				action := &WebSearchAction{
					Type:  "search",
					Query: legacyWebSearchQuery(p["input"]),
				}
				out.items = append(out.items, ResponsesInputItem{
					Type:   "web_search_call",
					ID:     legacyWebSearchCallID(id, i),
					Status: "completed",
					Action: action,
				})
				if strings.TrimSpace(id) != "" {
					pendingWebSearch[id] = len(out.items) - 1
				}
				continue
			}
			if err := writeDegraded(legacyServerToolUseText(name, p["input"])); err != nil {
				return parsedAssistantContent{}, err
			}
		case "web_search_tool_result":
			toolUseID, _ := p["tool_use_id"].(string)
			if idx, ok := pendingWebSearch[toolUseID]; ok {
				if sources := legacyWebSearchSources(p["content"]); len(sources) > 0 {
					out.items[idx].Action.Sources = sources
				}
				if errText := legacyWebSearchResultErrorText(p["content"]); errText != "" {
					out.items[idx].Status = "failed"
					if err := writeDegraded(errText); err != nil {
						return parsedAssistantContent{}, err
					}
				} else if extra := legacyWebSearchUnrepresentedText(p["content"]); extra != "" {
					// FORK-ANCHOR: assistant-anthropic-blocks-input-items（二开：已配对但无可用 url、
					// 也非错误对象的搜索结果降级为可读文本，不再在配对分支静默丢弃）
					if err := writeDegraded(extra); err != nil {
						return parsedAssistantContent{}, err
					}
				}
				continue
			}
			if err := writeDegraded(legacyWebSearchToolResultText(p["content"])); err != nil {
				return parsedAssistantContent{}, err
			}
		default:
			if partText != "" {
				trailingDegraded = false
				if err := write(&textBuilder, partText, false); err != nil {
					return parsedAssistantContent{}, err
				}
				continue
			}
			if typ == "" || typ == "text" {
				continue
			}
			// FORK-ANCHOR: assistant-anthropic-blocks-input-items（二开：未知 Anthropic 内容块
			// 没有 text 字段时降级为可读文本，不再整块静默消失）
			if err := writeDegraded(legacyAnthropicBlockFallbackText(p)); err != nil {
				return parsedAssistantContent{}, err
			}
		}
	}

	out.text = textBuilder.String()
	if trailingDegraded {
		out.text = strings.TrimSuffix(out.text, "\n")
	}
	out.reasoning = reasoningBuilder.String()
	return out, nil
}

// FORK-ANCHOR: legacy-websearch-block-input-items（二开：Anthropic server_tool_use 的 name
// 判定是否为 web_search 服务端工具）
// isLegacyWebSearchToolName 判断 Anthropic server_tool_use 的 name 是否是 web_search 服务端工具。
func isLegacyWebSearchToolName(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	return n == "web_search" || strings.HasPrefix(n, "web_search_")
}

// FORK-ANCHOR: web-search-call-legacy-id-convention（二开：legacy 生成的 web_search_call.id
// 统一用 ws_legacy_ 前缀原样保留原始 tool_use_id，空 ID 用确定性非空回退）
// legacyWebSearchCallID 把 Anthropic server_tool_use 的 id 转成 Responses
// web_search_call.id；统一加 ws_legacy_ 前缀保留原始 ID，避免与 native
// srvtoolu_ws_ 约定混淆。
func legacyWebSearchCallID(toolUseID string, index int) string {
	id := strings.TrimSpace(toolUseID)
	if id == "" {
		return fmt.Sprintf("ws_legacy_index_%d", index)
	}
	return "ws_legacy_" + id
}

// FORK-ANCHOR: legacy-websearch-block-input-items（二开：从 server_tool_use.input 读取搜索词）
// legacyWebSearchQuery 从 server_tool_use.input 读取搜索词。
func legacyWebSearchQuery(input any) string {
	params, ok := input.(map[string]any)
	if !ok {
		return ""
	}
	if query, _ := params["query"].(string); strings.TrimSpace(query) != "" {
		return strings.TrimSpace(query)
	}
	if queries, ok := params["queries"].([]any); ok {
		for _, raw := range queries {
			if query, _ := raw.(string); strings.TrimSpace(query) != "" {
				return strings.TrimSpace(query)
			}
		}
	}
	return ""
}

// FORK-ANCHOR: legacy-websearch-block-input-items（二开：把 web_search_tool_result 结果列表
// 压成 Responses web_search_call.action.sources 的 url 数组）
// legacyWebSearchSources 把 web_search_tool_result 的结果列表压成 Responses
// web_search_call.action.sources 的 url 数组。
func legacyWebSearchSources(content any) json.RawMessage {
	results, ok := content.([]any)
	if !ok {
		return nil
	}
	sources := make([]map[string]any, 0, len(results))
	seen := make(map[string]bool, len(results))
	for _, raw := range results {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		url, _ := item["url"].(string)
		url = strings.TrimSpace(url)
		if url == "" || seen[url] {
			continue
		}
		seen[url] = true
		sources = append(sources, map[string]any{"type": "url", "url": url})
	}
	if len(sources) == 0 {
		return nil
	}
	encoded, err := json.Marshal(sources)
	if err != nil {
		return nil
	}
	return encoded
}

// FORK-ANCHOR: legacy-websearch-block-input-items（二开：识别 Anthropic web_search_tool_result 的错误对象）
// legacyWebSearchResultErrorText 识别 Anthropic web_search_tool_result 的错误对象。
func legacyWebSearchResultErrorText(content any) string {
	errObj, ok := content.(map[string]any)
	if !ok {
		return ""
	}
	if code, _ := errObj["error_code"].(string); strings.TrimSpace(code) != "" {
		return "[web_search_tool_result error: " + strings.TrimSpace(code) + "]"
	}
	if typ, _ := errObj["type"].(string); typ == "web_search_tool_result_error" {
		return "[web_search_tool_result error]"
	}
	return ""
}

// FORK-ANCHOR: legacy-websearch-block-input-items（二开：未配对的 web_search_tool_result
// 降级为可读文本）
// legacyWebSearchToolResultText 把没有配对的 web_search_tool_result 降级成可读文本。
func legacyWebSearchToolResultText(content any) string {
	if text, ok := content.(string); ok {
		if trimmed := strings.TrimSpace(text); trimmed != "" {
			return "[web_search_tool_result: " + trimmed + "]"
		}
	}
	if errText := legacyWebSearchResultErrorText(content); errText != "" {
		return errText
	}
	if entries := legacyWebSearchResultEntries(content); len(entries) > 0 {
		return "[web_search_tool_result: " + strings.Join(entries, "; ") + "]"
	}
	if content != nil {
		if encoded, err := json.Marshal(legacySanitizeAnthropicMediaValue(content)); err == nil && len(encoded) > 0 &&
			string(encoded) != "null" && string(encoded) != "[]" && string(encoded) != "{}" {
			return "[web_search_tool_result: " + string(encoded) + "]"
		}
	}
	return "[web_search_tool_result]"
}

// FORK-ANCHOR: legacy-websearch-block-input-items（二开：把单条搜索结果压成可读文本）
// legacyWebSearchResultEntryText 把单条搜索结果压成可读文本。
func legacyWebSearchResultEntryText(item map[string]any) string {
	title, _ := item["title"].(string)
	url, _ := item["url"].(string)
	text, _ := item["text"].(string)
	title, url, text = strings.TrimSpace(title), strings.TrimSpace(url), strings.TrimSpace(text)
	switch {
	case title != "" && url != "":
		return title + " " + url
	case url != "":
		return url
	case title != "" && text != "":
		return title + " " + text
	case title != "":
		return title
	case text != "":
		return text
	}
	return ""
}

// FORK-ANCHOR: legacy-websearch-block-input-items（二开：汇总多条搜索结果的可读文本）
func legacyWebSearchResultEntries(content any) []string {
	results, ok := content.([]any)
	if !ok {
		return nil
	}
	entries := make([]string, 0, len(results))
	for _, raw := range results {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if entry := legacyWebSearchResultEntryText(item); entry != "" {
			entries = append(entries, entry)
		}
	}
	return entries
}

// FORK-ANCHOR: assistant-anthropic-blocks-input-items（二开：已配对搜索结果的剩余可读内容降级文本）
// legacyWebSearchUnrepresentedText 返回已配对 web_search_tool_result 中未被 url
// sources 承载的可读内容（例如只有 title/text 的结果或非错误对象），用于降级，
// 避免配对分支直接 continue 丢掉信息。
func legacyWebSearchUnrepresentedText(content any) string {
	switch value := content.(type) {
	case string:
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return "[web_search_tool_result: " + trimmed + "]"
		}
	case []any:
		var entries []string
		for _, raw := range value {
			item, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if url, _ := item["url"].(string); strings.TrimSpace(url) != "" {
				continue
			}
			if entry := legacyWebSearchResultEntryText(item); entry != "" {
				entries = append(entries, entry)
			}
		}
		if len(entries) > 0 {
			return "[web_search_tool_result: " + strings.Join(entries, "; ") + "]"
		}
	case map[string]any:
		if errText := legacyWebSearchResultErrorText(value); errText != "" {
			return errText
		}
		if encoded, err := json.Marshal(legacySanitizeAnthropicMediaValue(value)); err == nil && len(encoded) > 0 &&
			string(encoded) != "null" && string(encoded) != "{}" {
			return "[web_search_tool_result: " + string(encoded) + "]"
		}
	}
	return ""
}

// FORK-ANCHOR: assistant-anthropic-blocks-input-items（二开：未知 Anthropic 内容块降级可读文本）
// legacyAnthropicBlockFallbackText 把无法映射为 Responses 结构化输入项的 Anthropic
// 内容块（mcp_tool_use / mcp_tool_result / web_fetch_tool_result /
// code_execution_tool_result / container_upload 等）降级为可读文本。
// FORK-ANCHOR: legacy-messages-media-block-placeholder（二开：媒体分片（image_url /
// input_image / file / input_file / input_audio）降级为不含载荷的占位文本，避免把
// data URI / base64 整段倒进正文）
func legacyAnthropicBlockFallbackText(block map[string]any) string {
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
			if encoded, err := json.Marshal(input); err == nil && len(encoded) > 0 && string(encoded) != "null" {
				args = string(encoded)
			}
		}
		return "[" + blockType + ": " + name + " " + args + "]"
	case "mcp_tool_result", "web_fetch_tool_result", "code_execution_tool_result":
		if content, ok := block["content"]; ok && content != nil {
			if encoded, err := json.Marshal(legacySanitizeAnthropicMediaValue(content)); err == nil && len(encoded) > 0 && string(encoded) != "null" {
				return "[" + blockType + ": " + string(encoded) + "]"
			}
		}
	case "bash_code_execution_tool_result", "text_editor_code_execution_tool_result", "tool_search_tool_result":
		// FORK-ANCHOR: legacy-messages-anthropic-block-fallback（二开：代码执行 / 工具搜索类结果块
		// 输出含 stdout / content / tool_references 的可读文本，不再整块丢失）
		if value := legacyToolResultReadableText(block["content"]); value != "" {
			return "[" + blockType + ": " + value + "]"
		}
		return "[" + blockType + "]"
	case "container_upload":
		if fileID, _ := block["file_id"].(string); strings.TrimSpace(fileID) != "" {
			return "[container_upload: " + strings.TrimSpace(fileID) + "]"
		}
	case "tool_reference":
		if name, _ := block["tool_name"].(string); strings.TrimSpace(name) != "" {
			return "[tool_reference: " + strings.TrimSpace(name) + "]"
		}
	case "image", "image_url", "input_image":
		// FORK-ANCHOR: legacy-messages-media-block-placeholder（二开：图片块统一占位，不区分来源类型）
		return "[image block]"
	case "document":
		// FORK-ANCHOR: legacy-messages-media-block-placeholder（二开：文档块占位，不倾倒载荷）
		return "[document block]"
	case "file", "input_file":
		// FORK-ANCHOR: legacy-messages-media-block-placeholder（二开：文件块保留文件名占位，不倾倒载荷）
		return legacyAnthropicFileBlockPlaceholder(block)
	case "input_audio":
		// FORK-ANCHOR: legacy-messages-media-block-placeholder（二开：音频块占位，不倾倒 base64）
		return "[input_audio block]"
	}
	if blockType == "" {
		blockType = "unknown"
	}
	if encoded, err := json.Marshal(legacySanitizeAnthropicMediaValue(block)); err == nil && len(encoded) > 0 &&
		string(encoded) != "null" && string(encoded) != "{}" {
		return "[" + blockType + ": " + string(encoded) + "]"
	}
	return "[" + blockType + "]"
}

// FORK-ANCHOR: legacy-messages-anthropic-block-fallback（二开：从代码执行 / 工具搜索结果 content
// 提取 stdout、stderr、content 与 tool_references 的可读文本，嵌套媒体已换成占位）
// legacyToolResultReadableText 提取工具结果块的可读文本。
func legacyToolResultReadableText(content any) string {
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
	if encoded, err := json.Marshal(legacySanitizeAnthropicMediaValue(content)); err == nil {
		text := strings.TrimSpace(string(encoded))
		if text != "" && text != "null" && text != "{}" {
			return text
		}
	}
	return ""
}

// FORK-ANCHOR: legacy-messages-media-block-placeholder（二开：文件块从 Chat file.filename
// 或 Responses filename 读取文件名，输出 "[file block: <name>]" 占位）
// legacyAnthropicFileBlockPlaceholder 输出文件块的占位文本，保留文件名。
func legacyAnthropicFileBlockPlaceholder(block map[string]any) string {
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
// legacySanitizeAnthropicMediaValue 递归遍历 JSON 值，把其中的媒体块替换成占位文本。
func legacySanitizeAnthropicMediaValue(value any) any {
	switch v := value.(type) {
	case map[string]any:
		if typ, _ := v["type"].(string); strings.TrimSpace(typ) != "" {
			switch strings.TrimSpace(typ) {
			case "image", "image_url", "input_image":
				return "[image block]"
			case "document":
				return "[document block]"
			case "file", "input_file":
				return legacyAnthropicFileBlockPlaceholder(v)
			case "input_audio":
				return "[input_audio block]"
			}
		}
		out := make(map[string]any, len(v))
		for key, item := range v {
			out[key] = legacySanitizeAnthropicMediaValue(item)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = legacySanitizeAnthropicMediaValue(item)
		}
		return out
	case string:
		return legacyMediaPayloadPlaceholder(v)
	default:
		return value
	}
}

// FORK-ANCHOR: rr-low-media-sanitize-string-payload（二开：字符串载荷的 base64 降级——
// data URI 与超长 base64 串替换为占位，避免未知类型块和对象形态 tool_result 把
// 媒体原文倒进提示词；与 service 侧 legacyResponsesSanitizeAnthropicMediaValue 同规则）
const (
	// legacyMediaBase64PayloadMinLen 是「裸 base64 串」判为载荷的最小长度。低于该长度的
	// 字符串按正常文本处理，避免误伤短文本；data URI 不看长度，前缀本身就是媒体标记。
	legacyMediaBase64PayloadMinLen    = 512
	legacyMediaPayloadPlaceholderText = "[base64 payload omitted]"
)

// legacyMediaPayloadPlaceholder 把媒体载荷字符串换成占位文本，其余字符串原样返回。
func legacyMediaPayloadPlaceholder(value string) string {
	trimmed := strings.TrimSpace(value)
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "data:") {
		if strings.Contains(lower, ";base64,") {
			return legacyMediaPayloadPlaceholderText
		}
		return value
	}
	if !legacyMediaLooksLikeBase64Payload(trimmed) {
		return value
	}
	return legacyMediaPayloadPlaceholderText
}

// legacyMediaLooksLikeBase64Payload 判断字符串是否像一段 base64 载荷：长度达标且
// 字符集只含 base64 字母表与空白。正常句子含空格和标点，不会被判中。
func legacyMediaLooksLikeBase64Payload(value string) bool {
	if len(value) < legacyMediaBase64PayloadMinLen {
		return false
	}
	for _, r := range value {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9':
		case r == '+', r == '/', r == '=', r == '-', r == '_', r == '\r', r == '\n':
		default:
			return false
		}
	}
	return true
}

// FORK-ANCHOR: legacy-websearch-block-input-items（二开：无法映射成 Responses 结构项的服务端
// 工具调用降级成可读文本）
// legacyServerToolUseText 把无法映射成 Responses 结构项的服务端工具调用降级成可读文本。
func legacyServerToolUseText(name string, input any) string {
	name = strings.TrimSpace(name)
	if name == "" {
		name = "unknown"
	}
	args := "{}"
	if input != nil {
		if encoded, err := json.Marshal(input); err == nil && len(encoded) > 0 && string(encoded) != "null" {
			args = string(encoded)
		}
	}
	return "[server_tool_use: " + name + " " + args + "]"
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
// matching call a paired function_call with a deterministic call_id is
// synthesized upstream (see convertChatMessagesToResponsesInput).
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
			// FORK-ANCHOR: chat-input-audio-drop（二开：Responses 协议没有 input_audio，
			// 不再伪装成 data:audio/* 的 input_image 发给 Responses 上游；直接丢弃该分片）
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

// FORK-ANCHOR: rr-low-mixed-tools-per-item（二开：拆出单项转换，供混合 tools 按项合并复用；
// 原生 Responses 工具项返回 false，由调用方原位保留）
// convertChatToolToResponses converts one Chat-shaped tool definition. It returns
// false for entries that are not Chat-shaped, so callers can keep native
// Responses tools (custom / namespace / file_search ...) untouched.
func convertChatToolToResponses(t ChatTool) (ResponsesTool, bool) {
	toolType := strings.ToLower(strings.TrimSpace(t.Type))
	if toolType == "x_search" {
		return ResponsesTool{
			Type:                     "x_search",
			AllowedXHandles:          t.AllowedXHandles,
			ExcludedXHandles:         t.ExcludedXHandles,
			FromDate:                 t.FromDate,
			ToDate:                   t.ToDate,
			EnableImageUnderstanding: t.EnableImageUnderstanding,
			EnableVideoUnderstanding: t.EnableVideoUnderstanding,
		}, true
	}
	if strings.HasPrefix(toolType, "web_search") || toolType == "google_search" || toolType == "code_execution" {
		if strings.HasPrefix(toolType, "web_search") || toolType == "google_search" {
			return ResponsesTool{Type: "web_search"}, true
		}
		return ResponsesTool{Type: toolType}, true
	}
	if t.Type != "function" || t.Function == nil {
		return ResponsesTool{}, false
	}
	return ResponsesTool{
		Type:        "function",
		Name:        t.Function.Name,
		Description: t.Function.Description,
		Parameters:  t.Function.Parameters,
		Strict:      defaultStrictFalse(t.Function.Strict),
	}, true
}

// FORK-ANCHOR: rr-low-mixed-tools-per-item（二开：混合 tools 按项合并入口）
// ConvertChatToolsToResponsesMerged merges a raw tools[] array entry by entry:
// Chat-shaped entries are replaced in place with their Responses equivalents,
// native Responses tools keep their original position, and legacy functions[]
// are appended at the end. It reports false when nothing Chat-shaped is present,
// leaving the caller's original behavior untouched.
func ConvertChatToolsToResponsesMerged(rawTools any, functions []ChatFunction) ([]any, bool) {
	rawList, _ := rawTools.([]any)
	merged := make([]any, 0, len(rawList)+len(functions))
	changed := false
	for _, raw := range rawList {
		payload, err := json.Marshal(raw)
		if err != nil {
			merged = append(merged, raw)
			continue
		}
		var tool ChatTool
		if err := json.Unmarshal(payload, &tool); err != nil {
			merged = append(merged, raw)
			continue
		}
		converted, ok := convertChatToolToResponses(tool)
		if !ok {
			merged = append(merged, raw)
			continue
		}
		value, ok := jsonValueOf(converted)
		if !ok {
			merged = append(merged, raw)
			continue
		}
		merged = append(merged, value)
		changed = true
	}
	for _, f := range functions {
		value, ok := jsonValueOf(ResponsesTool{
			Type:        "function",
			Name:        f.Name,
			Description: f.Description,
			Parameters:  f.Parameters,
			Strict:      defaultStrictFalse(f.Strict),
		})
		if !ok {
			continue
		}
		merged = append(merged, value)
		changed = true
	}
	if !changed {
		return nil, false
	}
	return merged, true
}

func jsonValueOf(value any) (any, bool) {
	payload, err := json.Marshal(value)
	if err != nil {
		return nil, false
	}
	var decoded any
	if err := json.Unmarshal(payload, &decoded); err != nil {
		return nil, false
	}
	return decoded, true
}

// convertChatToolsToResponses maps Chat Completions tool definitions and legacy
// function definitions to Responses API tool definitions.
func convertChatToolsToResponses(tools []ChatTool, functions []ChatFunction) []ResponsesTool {
	var out []ResponsesTool

	for _, t := range tools {
		rt, ok := convertChatToolToResponses(t)
		if !ok {
			continue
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
