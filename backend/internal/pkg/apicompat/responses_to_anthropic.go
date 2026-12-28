package apicompat

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode"
)

// FORK-ANCHOR: responses-anthropic-bridge-thinking-signature-backfill-const (二开：Responses 桥空 thinking 签名补合成值)
//
// 与 service.syntheticThinkingSignature 同值；apicompat 包不能 import service，
// 两处常量必须保持一致（值一旦发布不要改）。
const responsesBridgeSyntheticThinkingSignature = "sub2api-native-thought-v1"

// ---------------------------------------------------------------------------
// Non-streaming: ResponsesResponse → AnthropicResponse
// ---------------------------------------------------------------------------

// ResponsesToAnthropic converts a Responses API response directly into an
// Anthropic Messages response. Reasoning output items are mapped to thinking
// blocks; function_call items become tool_use blocks.
func ResponsesToAnthropic(resp *ResponsesResponse, model string) *AnthropicResponse {
	out := &AnthropicResponse{
		ID:    resp.ID,
		Type:  "message",
		Role:  "assistant",
		Model: model,
		Usage: anthropicUsageFromResponsesUsage(nil),
	}

	blocks := make([]AnthropicContentBlock, 0)
	var refused bool

	for _, item := range resp.Output {
		switch item.Type {
		case "reasoning":
			reasoningText := responsesReasoningText(&ReasoningJoiner{}, 0, item)
			// Always surface encrypted_content as thinking.signature so Claude
			// Code / multi-turn clients can send it back. Signature-only
			// thinking blocks are valid when the model omits a visible summary.
			if reasoningText != "" || strings.TrimSpace(item.EncryptedContent) != "" {
				// FORK-ANCHOR: responses-anthropic-bridge-thinking-signature-backfill-nonstream (二开：上游不给 encrypted_content 时补合成签名，避免严格客户端把空签名 thinking 回放改标成 text)
				signature := item.EncryptedContent
				if strings.TrimSpace(signature) == "" {
					signature = responsesBridgeSyntheticThinkingSignature
				}
				blocks = append(blocks, AnthropicContentBlock{
					Type:      "thinking",
					Thinking:  reasoningText,
					Signature: signature,
				})
			}
		case "message":
			for _, part := range item.Content {
				refused = refused || part.Type == "refusal"
				text := ""
				switch part.Type {
				case "output_text":
					text = part.Text
				case "refusal":
					text = visibleOpenAIRefusal(part.Refusal)
				}
				if text != "" {
					// FORK-ANCHOR: cc-anthropic-bridge-thinking-tag-guard（非流式：标签内容搬进 thinking 块）
					visible, leaked := ccSplitThinkingTagsFromText(text)
					for _, thinking := range leaked {
						if strings.TrimSpace(thinking) == "" {
							continue
						}
						blocks = append(blocks, AnthropicContentBlock{
							Type:      "thinking",
							Thinking:  thinking,
							Signature: responsesBridgeSyntheticThinkingSignature,
						})
					}
					if visible != "" {
						blocks = append(blocks, AnthropicContentBlock{
							Type: "text",
							Text: visible,
						})
					}
				}
			}
		case "function_call":
			blocks = append(blocks, AnthropicContentBlock{
				Type: "tool_use",
				// FORK-ANCHOR: anthropic-tool-use-id-fallback-responses-function-call（二开：非流式 function_call 缺 call_id 时兜底）
				ID:    anthropicToolUseID(item.CallID),
				Name:  item.Name,
				Input: anthropicToolUseInput(item.Type, item.Name, item.Arguments),
			})
		case "custom_tool_call":
			if !resp.RenderCustomToolCalls || (resp.XAIServerSideSearch && IsServerSideSearchCall(item.Type, item.CallID)) {
				continue
			}
			blocks = append(blocks, AnthropicContentBlock{
				Type: "tool_use",
				// FORK-ANCHOR: anthropic-tool-use-id-fallback-responses-custom-tool-call（二开：非流式 custom_tool_call 缺 call_id 时兜底）
				ID:    anthropicToolUseID(item.CallID),
				Name:  item.Name,
				Input: anthropicToolUseInput(item.Type, item.Name, item.Input),
			})
		case "tool_search_call":
			blocks = append(blocks, toolSearchCallToolUse(item))
		case "web_search_call":
			if item.Status != "completed" {
				continue
			}
			toolUseID := "srvtoolu_" + item.ID
			query := ""
			if item.Action != nil {
				query = item.Action.Query
			}
			inputJSON, _ := json.Marshal(map[string]string{"query": query})
			blocks = append(blocks, AnthropicContentBlock{
				Type:  "server_tool_use",
				ID:    toolUseID,
				Name:  "web_search",
				Input: inputJSON,
			})
			blocks = append(blocks, AnthropicContentBlock{
				Type:      "web_search_tool_result",
				ToolUseID: toolUseID,
				Content:   webSearchCallResults(&item),
			})
		}
	}

	// FORK-ANCHOR: mtr-empty-output-content-array（二开：空 Responses output 返回空 content 数组，不再兜底空 text 块）
	out.Content = blocks

	out.StopReason = AnthropicStopReasonPtr(responsesStatusToAnthropicStopReason(resp, containsAnthropicToolUseBlock(blocks), refused))

	if resp.Usage != nil {
		out.Usage = anthropicUsageFromResponsesUsage(resp.Usage)
	}

	return out
}

func anthropicUsageFromResponsesUsage(usage *ResponsesUsage) AnthropicUsage {
	if usage == nil {
		return AnthropicUsage{CacheCreationInputTokensPresent: true, CacheReadInputTokensPresent: true}
	}

	cachedTokens := 0
	if usage.InputTokensDetails != nil {
		cachedTokens = usage.InputTokensDetails.CachedTokens
	}

	inputTokens := usage.InputTokens - cachedTokens - usage.CacheCreationInputTokens
	if inputTokens < 0 {
		inputTokens = 0
	}

	return AnthropicUsage{
		InputTokens:                     inputTokens,
		OutputTokens:                    usage.OutputTokens,
		CacheReadInputTokens:            cachedTokens,
		CacheCreationInputTokens:        usage.CacheCreationInputTokens,
		CacheCreationInputTokensPresent: true,
		CacheReadInputTokensPresent:     true,
	}
}

// Messages has no separate refusal content block. Preserve the explanation as
// visible text and signal the refusal in stop_reason.
func anthropicMessageText(part ResponsesContentPart) string {
	switch part.Type {
	case "output_text":
		return part.Text
	case "refusal":
		return part.Refusal
	}
	return ""
}

func responsesStatusToAnthropicStopReason(resp *ResponsesResponse, hasToolCall, refused bool) string {
	if resp != nil && resp.Status == "incomplete" && resp.IncompleteDetails != nil {
		switch resp.IncompleteDetails.Reason {
		case "max_output_tokens":
			return "max_tokens"
		case "content_filter":
			return "refusal"
		}
	}
	if refused {
		return "refusal"
	}
	if resp != nil && resp.Status == "completed" && hasToolCall {
		return "tool_use"
	}
	return "end_turn"
}

func containsAnthropicToolUseBlock(blocks []AnthropicContentBlock) bool {
	for _, block := range blocks {
		if block.Type == "tool_use" {
			return true
		}
	}
	return false
}

// anthropicToolUseInput returns the input of a non-streaming tool_use block,
// which must be a JSON object. An object is kept as it is. A function_call whose
// arguments are not an object (truncated by max_output_tokens, or empty) gets {};
// a custom_tool_call's free-form input is wrapped in the same {"input": ...}
// shape that downgrades a custom tool to a function tool, so that
// extractCustomToolCallInput gives the text back; an empty custom input is {} as
// it is in the streamed tool_use.
func anthropicToolUseInput(itemType, name, raw string) json.RawMessage {
	if trimmed := strings.TrimSpace(raw); strings.HasPrefix(trimmed, "{") && json.Valid([]byte(trimmed)) {
		return sanitizeAnthropicToolUseInput(name, raw)
	}
	if itemType == "custom_tool_call" && raw != "" {
		wrapped, err := json.Marshal(map[string]string{"input": raw})
		if err == nil {
			return wrapped
		}
	}
	return json.RawMessage("{}")
}

func sanitizeAnthropicToolUseInput(name string, raw string) json.RawMessage {
	if name != "Read" || raw == "" {
		return json.RawMessage(raw)
	}

	var input map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &input); err != nil {
		return json.RawMessage(raw)
	}

	if pages, ok := input["pages"]; !ok || string(pages) != `""` {
		return json.RawMessage(raw)
	}

	delete(input, "pages")
	sanitized, err := json.Marshal(input)
	if err != nil {
		return json.RawMessage(raw)
	}
	return sanitized
}

// ---------------------------------------------------------------------------
// Streaming: ResponsesStreamEvent → []AnthropicStreamEvent (stateful converter)
// ---------------------------------------------------------------------------

// responsesTextPart identifies one output_text or refusal part of a streamed response.
type responsesTextPart struct {
	OutputIndex  int
	ContentIndex int
	Refusal      bool
}

// ResponsesEventToAnthropicState tracks state for converting a sequence of
// Responses SSE events directly into Anthropic SSE events.
type ResponsesEventToAnthropicState struct {
	MessageStartSent bool
	MessageStopSent  bool

	ContentBlockIndex         int
	ContentBlockOpen          bool
	CurrentBlockType          string // "text" | "thinking" | "tool_use"
	CurrentToolName           string
	CurrentToolArgs           string
	CurrentToolHadDelta       bool
	currentToolArgsBuffer     *strings.Builder
	currentToolArgsValidation *streamStringBytes
	thinkingJoiners           map[int]ReasoningJoiner // by content block index
	// PendingThinkingSignature is filled from reasoning.encrypted_content and
	// emitted as signature_delta before the thinking block is closed.
	PendingThinkingSignature string
	// FORK-ANCHOR: responses-anthropic-empty-thinking-no-synthetic-sig（二开：记录当前 thinking 块是否收到非空白正文）
	// currentThinkingHasText 标记当前打开的 thinking 块是否收到过非空白思考正文；
	// 空正文且无真签名的块关闭时不补合成签名。
	currentThinkingHasText bool
	// FORK-ANCHOR: mtr-thinking-terminal-signature-backfill-state（二开：记录当前 thinking 块的 reasoning item id，供终止 output 回填真签名）
	currentThinkingItemID string
	// FORK-ANCHOR: mtr-tool-args-backfill-item-done-state（二开：记录当前 tool_use 块的 item id，output_index 映射缺失时兜底匹配）
	currentToolItemID string
	// FORK-ANCHOR: mtr-refusal-prefix-once-state（二开：流式 refusal 的 "Refusal: " 前缀只加一次）
	// refusalPrefixSent 标记当前消息已发出 refusal 可见前缀，后续 refusal.delta 原样透传。
	refusalPrefixSent bool
	HasToolCall       bool

	// textGuard 把上游正文里的 <thinking> 等标签搬进 thinking 块。
	// FORK-ANCHOR: cc-anthropic-bridge-thinking-tag-guard（Responses 上游 → Anthropic 客户端）
	textGuard ccTextGuard

	// XAIServerSideSearch is set by callers whose upstream is xAI. A
	// custom_tool_call that IsServerSideSearchCall then never becomes a tool_use
	// block, because xAI runs it itself.
	XAIServerSideSearch bool

	// OutputIndexToBlockIdx maps Responses output_index → Anthropic content block index.
	OutputIndexToBlockIdx map[int]int

	// textByPart records the text already delivered for each message part
	// so that a done payload can be reconciled against it. It outlives the
	// content block; closeCurrentBlock must not reset it.
	textByPart map[responsesTextPart]*strings.Builder
	// A streamed preface must not suppress a refusal carried only on done.
	textDelivered    bool
	refusalDelivered bool
	// A structured refusal may have no explanation to deliver.
	refused bool

	InputTokens              int
	OutputTokens             int
	CacheReadInputTokens     int
	CacheCreationInputTokens int

	ResponseID string
	Model      string
	Created    int64
}

// NewResponsesEventToAnthropicState returns an initialised stream state.
func NewResponsesEventToAnthropicState() *ResponsesEventToAnthropicState {
	return &ResponsesEventToAnthropicState{
		OutputIndexToBlockIdx: make(map[int]int),
		textByPart:            make(map[responsesTextPart]*strings.Builder),
		thinkingJoiners:       make(map[int]ReasoningJoiner),
		Created:               time.Now().Unix(),
	}
}

// ResponsesEventToAnthropicEvents converts a single Responses SSE event into
// zero or more Anthropic SSE events, updating state as it goes.
func ResponsesEventToAnthropicEvents(
	evt *ResponsesStreamEvent,
	state *ResponsesEventToAnthropicState,
) []AnthropicStreamEvent {
	var events []AnthropicStreamEvent
	switch evt.Type {
	case "response.created":
		return resToAnthHandleCreated(evt, state)
	case "response.output_item.added":
		events = resToAnthHandleOutputItemAdded(evt, state)
	case "response.output_text.delta":
		events = resToAnthHandleTextDelta(evt, state)
	case "response.output_text.done":
		events = resToAnthHandleTextDone(evt, state)
	case "response.refusal.delta":
		// FORK-ANCHOR: mtr-refusal-prefix-once（二开：流式 refusal 前缀只加一次，后续 delta 原样透传）
		events = resToAnthHandleRefusalDelta(evt, state)
	case "response.refusal.done":
		events = resToAnthHandleBlockDone(state)
	case "response.function_call_arguments.delta",
		// custom/freeform 工具的输入增量与 function_call 参数增量同形。
		"response.custom_tool_call_input.delta":
		events = resToAnthHandleFuncArgsDelta(evt, state)
	case "response.function_call_arguments.done":
		events = resToAnthHandleFuncArgsDone(evt, state)
	case "response.output_item.done":
		events = resToAnthHandleOutputItemDone(evt, state)
	case "response.reasoning_summary_text.delta",
		// 原始推理文本增量，与 reasoning summary 一样映射为 thinking。
		"response.reasoning_text.delta":
		events = resToAnthHandleReasoningDelta(evt, state)
	case "response.reasoning_summary_text.done":
		// Keep the thinking block open until response.output_item.done.
		// Grok/Codex attach encrypted_content on the finished reasoning item;
		// closing early would drop signature_delta and break multi-turn cache.
		return nil
	// response.done 是 Realtime/WS 与项目透传路径使用的终止别名；
	// 普通 Responses HTTP SSE 的公开终止事件仍以 response.completed 为主。
	case "response.completed", "response.done", "response.incomplete", "response.failed":
		events = resToAnthHandleCompleted(evt, state)
	default:
		return nil
	}
	// FORK-ANCHOR: mtr-message-start-fallback（二开：上游省略 response.created 时，首个输出事件前补发 message_start）
	if len(events) > 0 && !state.MessageStartSent {
		state.MessageStartSent = true
		events = append([]AnthropicStreamEvent{resToAnthMessageStartEvent(state)}, events...)
	}
	return events
}

// FORK-ANCHOR: mtr-refusal-prefix-once-helper（二开：流式 refusal 一次性前缀；全空白前缀前 delta 丢弃，保留首块尾部空白）
func resToAnthHandleRefusalDelta(evt *ResponsesStreamEvent, state *ResponsesEventToAnthropicState) []AnthropicStreamEvent {
	if evt.Delta == "" {
		return nil
	}
	text := evt.Delta
	if !state.refusalPrefixSent {
		trimmed := strings.TrimLeftFunc(text, unicode.IsSpace)
		if trimmed == "" {
			return nil
		}
		text = "Refusal: " + trimmed
		state.refusalPrefixSent = true
	}
	deltaEvt := *evt
	deltaEvt.Delta = text
	return resToAnthHandleTextDelta(&deltaEvt, state)
}

func visibleOpenAIRefusal(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	return "Refusal: " + text
}

// FinalizeResponsesAnthropicStream emits synthetic termination events if the
// stream ended without a proper completion event.
func FinalizeResponsesAnthropicStream(state *ResponsesEventToAnthropicState) []AnthropicStreamEvent {
	if !state.MessageStartSent || state.MessageStopSent {
		return nil
	}

	var events []AnthropicStreamEvent
	// FORK-ANCHOR: cc-anthropic-bridge-thinking-tag-guard（流结束释放守卫缓冲）
	// FORK-ANCHOR: mtr-low-boundary-release-untracked（二开：N2 — 边界释放改走不记
	// textByPart 的释放助手，避免把片段记到空 part {0,0} 污染 done 对账）
	events = append(events, resToAnthReleaseGuardHeld(state)...)
	events = append(events, closeCurrentBlock(state)...)

	stopReason := "end_turn"
	if state.refused {
		stopReason = "refusal"
	} else if state.HasToolCall {
		stopReason = "tool_use"
	}

	events = append(events,
		AnthropicStreamEvent{
			Type: "message_delta",
			Delta: &AnthropicDelta{
				StopReason: stopReason,
			},
			Usage: &AnthropicUsage{
				InputTokens:                     state.InputTokens,
				OutputTokens:                    state.OutputTokens,
				CacheReadInputTokens:            state.CacheReadInputTokens,
				CacheCreationInputTokens:        state.CacheCreationInputTokens,
				CacheCreationInputTokensPresent: true,
				CacheReadInputTokensPresent:     true,
			},
		},
		AnthropicStreamEvent{Type: "message_stop"},
	)
	state.MessageStopSent = true
	return events
}

// ResponsesAnthropicEventToSSE formats an AnthropicStreamEvent as an SSE line pair.
func ResponsesAnthropicEventToSSE(evt AnthropicStreamEvent) (string, error) {
	data, err := json.Marshal(evt)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("event: %s\ndata: %s\n\n", evt.Type, data), nil
}

// --- internal handlers ---

func resToAnthHandleCreated(evt *ResponsesStreamEvent, state *ResponsesEventToAnthropicState) []AnthropicStreamEvent {
	if evt.Response != nil {
		state.ResponseID = evt.Response.ID
		// Only use upstream model if no override was set (e.g. originalModel)
		if state.Model == "" {
			state.Model = evt.Response.Model
		}
	}

	if state.MessageStartSent {
		return nil
	}
	state.MessageStartSent = true

	// Official Anthropic message_start uses stop_reason: null and usage with
	// input_tokens when known. We leave StopReason nil (JSON null) and usage
	// zeros until response.completed; never emit stop_reason:"" which breaks
	// strict clients' turn-finalization / session usage accounting.
	// FORK-ANCHOR: mtr-message-start-fallback-created（二开：复用抽出的 message_start 构造 helper）
	return []AnthropicStreamEvent{resToAnthMessageStartEvent(state)}
}

// FORK-ANCHOR: mtr-message-start-fallback-helper（二开：message_start 构造逻辑抽出，供 response.created 与省略 created 的兜底共用）
func resToAnthMessageStartEvent(state *ResponsesEventToAnthropicState) AnthropicStreamEvent {
	// FORK-ANCHOR: mtr-message-start-id-fallback（二开：上游省略 response.created 时合成非空 message.id）
	if strings.TrimSpace(state.ResponseID) == "" {
		state.ResponseID = generateResponsesID()
	}
	return AnthropicStreamEvent{
		Type: "message_start",
		Message: &AnthropicResponse{
			ID:         state.ResponseID,
			Type:       "message",
			Role:       "assistant",
			Content:    []AnthropicContentBlock{},
			Model:      state.Model,
			StopReason: nil,
			Usage: AnthropicUsage{
				InputTokens:                     0,
				OutputTokens:                    0,
				CacheCreationInputTokensPresent: true,
				CacheReadInputTokensPresent:     true,
			},
		},
	}
}

func resToAnthHandleOutputItemAdded(evt *ResponsesStreamEvent, state *ResponsesEventToAnthropicState) []AnthropicStreamEvent {
	if evt.Item == nil {
		return nil
	}

	switch evt.Item.Type {
	// function_call 与 custom_tool_call（custom/freeform 工具，如新版 apply_patch）
	// 同样映射为 Anthropic 的 tool_use 块。
	case "function_call", "custom_tool_call":
		if state.XAIServerSideSearch && IsServerSideSearchCall(evt.Item.Type, evt.Item.CallID) {
			return nil
		}
		var events []AnthropicStreamEvent
		// FORK-ANCHOR: mtr-tag-guard-finish-on-block-boundary（二开：工具调用/新块边界先收尾标签
		// 守卫并重置 mode，否则工具调用后的新文本块行首思考标签不会被拦截；对齐 CC 直桥）
		// FORK-ANCHOR: mtr-low-boundary-release-untracked（二开：N2 — 边界释放不记 textByPart，
		// 片段属于哪个 part 无法确定，记入任何 part 都会污染该 part 的 done 对账）
		events = append(events, resToAnthReleaseGuardHeld(state)...)
		events = append(events, closeCurrentBlock(state)...)

		idx := state.ContentBlockIndex
		state.OutputIndexToBlockIdx[evt.OutputIndex] = idx
		state.ContentBlockOpen = true
		state.CurrentBlockType = "tool_use"
		state.CurrentToolName = evt.Item.Name
		// FORK-ANCHOR: mtr-tool-args-backfill-item-done-added（二开：记录当前 tool_use 块的 item id）
		state.currentToolItemID = evt.Item.ID
		state.CurrentToolArgs = ""
		state.currentToolArgsBuffer = nil
		state.currentToolArgsValidation = nil
		state.CurrentToolHadDelta = false
		state.HasToolCall = true

		events = append(events, AnthropicStreamEvent{
			Type:  "content_block_start",
			Index: &idx,
			ContentBlock: &AnthropicContentBlock{
				Type: "tool_use",
				// FORK-ANCHOR: anthropic-tool-use-id-fallback-responses-stream-added（二开：流式 output_item.added 缺 call_id 时兜底）
				ID:    anthropicToolUseID(evt.Item.CallID),
				Name:  evt.Item.Name,
				Input: json.RawMessage("{}"),
			},
		})
		return events

	case "reasoning":
		var events []AnthropicStreamEvent
		// FORK-ANCHOR: mtr-tag-guard-finish-on-block-boundary（二开：工具调用/新块边界先收尾标签
		// 守卫并重置 mode，否则工具调用后的新文本块行首思考标签不会被拦截；对齐 CC 直桥）
		// FORK-ANCHOR: mtr-low-boundary-release-untracked（二开：N2 — 边界释放不记 textByPart，
		// 片段属于哪个 part 无法确定，记入任何 part 都会污染该 part 的 done 对账）
		events = append(events, resToAnthReleaseGuardHeld(state)...)
		events = append(events, closeCurrentBlock(state)...)

		idx := state.ContentBlockIndex
		state.OutputIndexToBlockIdx[evt.OutputIndex] = idx
		state.ContentBlockOpen = true
		state.CurrentBlockType = "thinking"
		// FORK-ANCHOR: responses-anthropic-empty-thinking-no-synthetic-sig（二开：打开 reasoning 块时重置正文标记）
		// FORK-ANCHOR: mtr-thinking-terminal-signature-backfill-added（二开：记录 reasoning item id 供终止签名回填匹配）
		state.PendingThinkingSignature = strings.TrimSpace(evt.Item.EncryptedContent)
		state.currentThinkingHasText = false
		state.currentThinkingItemID = evt.Item.ID

		events = append(events, AnthropicStreamEvent{
			Type:  "content_block_start",
			Index: &idx,
			ContentBlock: &AnthropicContentBlock{
				Type:     "thinking",
				Thinking: "",
			},
		})
		return events

	case "message":
		// FORK-ANCHOR: mtr-low-message-item-boundary（二开：N3 — 新的 message 项是新的文本边界：
		// 先释放守卫滞留缓冲（否则首条 message 正文判 Inactive 后，第二条 message 的行首
		// 思考标签会原样泄露进可见正文），再关闭当前块，使新 message 的正文独立成块、
		// 由全新守卫状态路由）
		var events []AnthropicStreamEvent
		events = append(events, resToAnthReleaseGuardHeld(state)...)
		events = append(events, closeCurrentBlock(state)...)
		return events
	}

	return nil
}

func resToAnthHandleTextDelta(evt *ResponsesStreamEvent, state *ResponsesEventToAnthropicState) []AnthropicStreamEvent {
	return resToAnthEmitText(evt.Delta, resToAnthTextPartOf(evt), state)
}

func resToAnthTextPartOf(evt *ResponsesStreamEvent) responsesTextPart {
	return responsesTextPart{
		OutputIndex:  evt.OutputIndex,
		ContentIndex: evt.ContentIndex,
		Refusal:      evt.Type == "response.refusal.delta" || evt.Type == "response.refusal.done",
	}
}

// resToAnthEmitText opens a text block when needed, emits text, and records it
// against its part so that a later payload for the same part is reconciled
// against what the client already received. 正文以 <thinking> 等标签开头时，
// 标签内容由守卫改道进入 thinking 块，不进入可见正文。
func resToAnthEmitText(text string, part responsesTextPart, state *ResponsesEventToAnthropicState) []AnthropicStreamEvent {
	if state.MessageStopSent {
		return nil
	}
	state.refused = state.refused || part.Refusal
	if text == "" {
		return nil
	}
	return resToAnthEmitSpans(state.textGuard.feed(text), part, state)
}

// resToAnthEmitSpans 把守卫输出的文本片段映射到 Anthropic 事件。
func resToAnthEmitSpans(spans []ccTextSpan, part responsesTextPart, state *ResponsesEventToAnthropicState) []AnthropicStreamEvent {
	var events []AnthropicStreamEvent
	for _, span := range spans {
		if span.Text == "" {
			continue
		}
		if span.Kind == ccTextSpanThinking {
			events = append(events, resToAnthEmitThinkingText(span.Text, state)...)
			continue
		}
		events = append(events, resToAnthEmitPlainText(span.Text, part, state)...)
	}
	return events
}

// resToAnthEmitThinkingText 打开 thinking 块并写入思考增量。
func resToAnthEmitThinkingText(text string, state *ResponsesEventToAnthropicState) []AnthropicStreamEvent {
	var events []AnthropicStreamEvent
	if !state.ContentBlockOpen || state.CurrentBlockType != "thinking" {
		events = append(events, closeCurrentBlock(state)...)

		idx := state.ContentBlockIndex
		state.ContentBlockOpen = true
		state.CurrentBlockType = "thinking"
		// FORK-ANCHOR: responses-anthropic-empty-thinking-no-synthetic-sig（二开：新开 thinking 块时重置正文标记）
		// FORK-ANCHOR: mtr-thinking-terminal-signature-backfill-tag-open（二开：标签改道开启的 thinking 块没有对应 reasoning item）
		// FORK-ANCHOR: mtr-pending-thinking-signature-reset（二开：新开 thinking 块不继承上一 reasoning 的残留签名）
		state.currentThinkingHasText = false
		state.currentThinkingItemID = ""
		state.PendingThinkingSignature = ""

		events = append(events, AnthropicStreamEvent{
			Type:  "content_block_start",
			Index: &idx,
			ContentBlock: &AnthropicContentBlock{
				Type: "thinking",
			},
		})
	}
	// FORK-ANCHOR: responses-anthropic-empty-thinking-no-synthetic-sig（二开：仅非空白思考正文才计入补签条件）
	if strings.TrimSpace(text) != "" {
		state.currentThinkingHasText = true
	}

	idx := state.ContentBlockIndex
	events = append(events, AnthropicStreamEvent{
		Type:  "content_block_delta",
		Index: &idx,
		Delta: &AnthropicDelta{
			Type:     "thinking_delta",
			Thinking: text,
		},
	})
	return events
}

// resToAnthEmitPlainText 写出一段可见正文。
func resToAnthEmitPlainText(text string, part responsesTextPart, state *ResponsesEventToAnthropicState) []AnthropicStreamEvent {
	if text == "" {
		return nil
	}

	events := resToAnthEnsureTextBlock(state)
	resToAnthTrackDeliveredText(part, text, state)

	idx := state.ContentBlockIndex
	return append(events, AnthropicStreamEvent{
		Type:  "content_block_delta",
		Index: &idx,
		Delta: &AnthropicDelta{
			Type: "text_delta",
			Text: text,
		},
	})
}

// resToAnthEnsureTextBlock 保证 text 块处于打开状态，否则先关闭当前块再开新块。
// FORK-ANCHOR: mtr-low-emit-plaintext-refactor（二开：开块逻辑抽出，供记录与不记录
// textByPart 的两条正文写出路径共用）
func resToAnthEnsureTextBlock(state *ResponsesEventToAnthropicState) []AnthropicStreamEvent {
	if state.ContentBlockOpen && state.CurrentBlockType == "text" {
		return nil
	}

	var events []AnthropicStreamEvent
	events = append(events, closeCurrentBlock(state)...)

	idx := state.ContentBlockIndex
	state.ContentBlockOpen = true
	state.CurrentBlockType = "text"

	return append(events, AnthropicStreamEvent{
		Type:  "content_block_start",
		Index: &idx,
		ContentBlock: &AnthropicContentBlock{
			Type: "text",
			Text: "",
		},
	})
}

// resToAnthTrackDeliveredText 按 part 记录已写出的可见正文，供 done/终止载荷对账。
func resToAnthTrackDeliveredText(part responsesTextPart, text string, state *ResponsesEventToAnthropicState) {
	delivered, ok := state.textByPart[part]
	if !ok {
		delivered = &strings.Builder{}
		state.textByPart[part] = delivered
	}
	_, _ = delivered.WriteString(text)
	if part.Refusal {
		state.refusalDelivered = true
	} else {
		state.textDelivered = true
	}
}

// resToAnthEmitPlainTextUntracked 写出可见正文但不记 textByPart、不置 textDelivered。
// FORK-ANCHOR: mtr-low-release-untracked-text（二开：N2 — 边界释放的片段无法归属到任何
// output_text part，记入任何 part（旧实现记到空 part {0,0}）都会让该 part 的 done 对账
// 拿到被污染的已发前缀：多 part 交错时 done 恢复会从中段切片、产出无法路由的尾巴，或
// 吞掉本应恢复的后缀；不记录使各 part 的 done 对账把权威载荷当全文重新路由）
func resToAnthEmitPlainTextUntracked(text string, state *ResponsesEventToAnthropicState) []AnthropicStreamEvent {
	if text == "" {
		return nil
	}

	events := resToAnthEnsureTextBlock(state)

	idx := state.ContentBlockIndex
	return append(events, AnthropicStreamEvent{
		Type:  "content_block_delta",
		Index: &idx,
		Delta: &AnthropicDelta{
			Type: "text_delta",
			Text: text,
		},
	})
}

// FORK-ANCHOR: mtr-low-guard-held-helper（二开：MR-02 — 标签守卫扣住未发出的正文
// （行首空白缓冲 + 未决缓冲），与 finish() 会发出的内容同源但不发出）
func resToAnthGuardHeld(state *ResponsesEventToAnthropicState) string {
	return string(state.textGuard.linePrefix) + string(state.textGuard.pending)
}

// FORK-ANCHOR: mtr-low-guard-silent-reset（二开：MR-02 — 静默清空守卫滞留缓冲并复位回
// Deciding，不向客户端发出任何片段；仅当滞留片段被权威 done/终止载荷覆盖时使用，
// 片段内容由载荷重新喂入，不丢不重）
func resToAnthResetGuard(state *ResponsesEventToAnthropicState) {
	g := &state.textGuard
	g.pending = g.pending[:0]
	g.linePrefix = g.linePrefix[:0]
	g.mode = ccTextGuardDeciding
	g.inThinking = false
	g.thinkingTag = ""
	g.atLineStart = true
	g.inFence = false
}

// FORK-ANCHOR: mtr-low-release-guard-helper（二开：N1/N2 — 在块边界与 done 点释放标签
// 守卫的滞留缓冲：片段照发客户端（未闭合标签内的内容归 thinking，普通文本归 text），
// 但可见片段不记 textByPart、不置 textDelivered，避免污染各 part 的 done 对账）
func resToAnthReleaseGuardHeld(state *ResponsesEventToAnthropicState) []AnthropicStreamEvent {
	spans := state.textGuard.finish()
	var events []AnthropicStreamEvent
	for _, span := range spans {
		if span.Text == "" {
			continue
		}
		if span.Kind == ccTextSpanThinking {
			events = append(events, resToAnthEmitThinkingText(span.Text, state)...)
			continue
		}
		events = append(events, resToAnthEmitPlainTextUntracked(span.Text, state)...)
	}
	return events
}

// resToAnthRecoverText emits the tail of a finished text payload that never
// reached the client. Streamed text cannot be recalled, so a payload that does
// not extend what was already delivered is left alone.
//
// FORK-ANCHOR: mtr-low-recover-reconcile-guard（二开：MR-02 — done 载荷重喂前先对账
// 标签守卫的滞留缓冲：滞留片段是载荷延续的前缀时静默清空守卫，让权威载荷从头重新
// 路由（片段既不与载荷拼接出标签垃圾，也不被重复发出）；不是前缀时按边界语义释放
// 片段（不记 textByPart，不污染对账），再按原已发前缀对账）
func resToAnthRecoverText(text string, part responsesTextPart, state *ResponsesEventToAnthropicState) []AnthropicStreamEvent {
	builder, known := state.textByPart[part]
	alreadyDelivered := state.textDelivered
	if part.Refusal {
		alreadyDelivered = state.refusalDelivered
	}
	if !known && alreadyDelivered {
		// The payload is indexed differently from every delta seen so far, so
		// which part it finishes cannot be established. Recovering it could
		// repeat an answer the client already has, which is worse than leaving
		// a partially delivered one alone.
		return nil
	}

	held := resToAnthGuardHeld(state)
	delivered := ""
	if known {
		delivered = builder.String()
	}
	var guardEvents []AnthropicStreamEvent
	if held != "" {
		if strings.HasPrefix(text, delivered) && strings.HasPrefix(text[len(delivered):], held) {
			resToAnthResetGuard(state)
		} else {
			guardEvents = append(guardEvents, resToAnthReleaseGuardHeld(state)...)
		}
	}

	if text == delivered || !strings.HasPrefix(text, delivered) {
		return guardEvents
	}
	return append(guardEvents, resToAnthEmitText(text[len(delivered):], part, state)...)
}

// resToAnthHandleTextDone recovers text that upstream carried only on the done
// event before closing the block, which some streams use instead of sending
// output_text.delta at all.
func resToAnthHandleTextDone(evt *ResponsesStreamEvent, state *ResponsesEventToAnthropicState) []AnthropicStreamEvent {
	if state.MessageStopSent {
		// The message is already terminated; a late payload cannot be delivered
		// without emitting a content block after message_stop.
		return resToAnthHandleBlockDone(state)
	}

	part := resToAnthTextPartOf(evt)
	text := evt.Text
	if part.Refusal {
		state.refused = true
		text = evt.Refusal
	}
	events := resToAnthRecoverText(text, part, state)
	return append(events, resToAnthHandleBlockDone(state)...)
}

func resToAnthHandleFuncArgsDelta(evt *ResponsesStreamEvent, state *ResponsesEventToAnthropicState) []AnthropicStreamEvent {
	if evt.Delta == "" {
		return nil
	}

	if state.CurrentBlockType == "tool_use" && state.CurrentToolName == "Read" {
		previousArgs := state.CurrentToolArgs
		state.CurrentToolArgs = appendStreamString(&state.currentToolArgsBuffer, state.CurrentToolArgs, evt.Delta)
		if state.CurrentToolHadDelta || !json.Valid(appendStreamStringBytes(&state.currentToolArgsValidation, previousArgs, state.CurrentToolArgs, evt.Delta)) {
			return nil
		}

		blockIdx, ok := state.OutputIndexToBlockIdx[evt.OutputIndex]
		if !ok {
			return nil
		}
		state.CurrentToolHadDelta = true
		sanitized := sanitizeAnthropicToolUseInput(state.CurrentToolName, state.CurrentToolArgs)
		return []AnthropicStreamEvent{{
			Type:  "content_block_delta",
			Index: &blockIdx,
			Delta: &AnthropicDelta{
				Type:        "input_json_delta",
				PartialJSON: string(sanitized),
			},
		}}
	}

	if state.CurrentBlockType == "tool_use" {
		state.CurrentToolHadDelta = true
	}

	blockIdx, ok := state.OutputIndexToBlockIdx[evt.OutputIndex]
	if !ok {
		return nil
	}
	// FORK-ANCHOR: mtr-tool-args-stream-repair-delta（二开：非 Read 工具流式分片边发边累积原始参数，供关闭前合法性校验与修复）
	if state.CurrentBlockType == "tool_use" && blockIdx == state.ContentBlockIndex {
		state.CurrentToolArgs = appendStreamString(&state.currentToolArgsBuffer, state.CurrentToolArgs, evt.Delta)
	}

	return []AnthropicStreamEvent{{
		Type:  "content_block_delta",
		Index: &blockIdx,
		Delta: &AnthropicDelta{
			Type:        "input_json_delta",
			PartialJSON: evt.Delta,
		},
	}}
}

func resToAnthHandleFuncArgsDone(evt *ResponsesStreamEvent, state *ResponsesEventToAnthropicState) []AnthropicStreamEvent {
	if !state.ContentBlockOpen {
		return nil
	}
	if state.CurrentBlockType != "tool_use" {
		return resToAnthHandleBlockDone(state)
	}

	raw := evt.Arguments
	if raw == "" {
		raw = state.CurrentToolArgs
	}
	if raw == "" || state.CurrentToolHadDelta {
		return closeCurrentBlock(state)
	}
	// FORK-ANCHOR: mtr-tool-args-stream-repair-done（二开：done-only 工具参数先规范为合法 JSON 再下发，非法可修复则修复，否则回退 {}）
	raw = resToAnthNormalizeDoneToolArguments(raw)
	if state.CurrentToolName == "Read" {
		sanitized := sanitizeAnthropicToolUseInput(state.CurrentToolName, raw)
		if len(sanitized) == 0 {
			return closeCurrentBlock(state)
		}
		raw = string(sanitized)
	}

	// 从事件的 OutputIndex 解析正确的 block index，与 resToAnthHandleFuncArgsDelta 对齐
	blockIdx, ok := state.OutputIndexToBlockIdx[evt.OutputIndex]
	if !ok {
		blockIdx = state.ContentBlockIndex
	}

	// 如果 block 已关闭（ContentBlockIndex 已越过它），说明 arguments 已通过 delta 流式发完，不再补发
	if !state.ContentBlockOpen || blockIdx != state.ContentBlockIndex {
		return nil
	}

	events := []AnthropicStreamEvent{{
		Type:  "content_block_delta",
		Index: &blockIdx,
		Delta: &AnthropicDelta{
			Type:        "input_json_delta",
			PartialJSON: raw,
		},
	}}
	events = append(events, closeCurrentBlock(state)...)
	return events
}

func resToAnthHandleReasoningDelta(evt *ResponsesStreamEvent, state *ResponsesEventToAnthropicState) []AnthropicStreamEvent {
	if evt.Delta == "" {
		return nil
	}

	blockIdx, ok := state.OutputIndexToBlockIdx[evt.OutputIndex]
	if !ok {
		return nil
	}
	// FORK-ANCHOR: responses-anthropic-empty-thinking-no-synthetic-sig（二开：收到非空白思考正文后标记当前 thinking 块）
	if blockIdx == state.ContentBlockIndex && state.ContentBlockOpen && state.CurrentBlockType == "thinking" &&
		strings.TrimSpace(evt.Delta) != "" {
		state.currentThinkingHasText = true
	}

	joiner := state.thinkingJoiners[blockIdx]
	thinking := joiner.Join(evt.OutputIndex, evt.SummaryIndex, evt.Delta)
	state.thinkingJoiners[blockIdx] = joiner

	return []AnthropicStreamEvent{{
		Type:  "content_block_delta",
		Index: &blockIdx,
		Delta: &AnthropicDelta{
			Type:     "thinking_delta",
			Thinking: thinking,
		},
	}}
}

func resToAnthHandleBlockDone(state *ResponsesEventToAnthropicState) []AnthropicStreamEvent {
	// FORK-ANCHOR: mtr-low-block-done-release-guard（二开：N1 — refusal.done 等 done 类
	// 关块点先释放守卫滞留缓冲再关块，滞留不跨块边界；消息已终止时不释放，避免
	// message_stop 之后再出内容）
	var events []AnthropicStreamEvent
	if !state.MessageStopSent {
		events = append(events, resToAnthReleaseGuardHeld(state)...)
	}
	if !state.ContentBlockOpen {
		return events
	}
	return append(events, closeCurrentBlock(state)...)
}

func resToAnthHandleOutputItemDone(evt *ResponsesStreamEvent, state *ResponsesEventToAnthropicState) []AnthropicStreamEvent {
	if evt.Item == nil {
		return nil
	}

	// Handle web_search_call → synthesize server_tool_use + web_search_tool_result blocks.
	// FORK-ANCHOR: mtr-low-item-done-release-guard（二开：N1 — done 类关块点先释放守卫
	// 滞留缓冲再关块，滞留不跨块边界；reasoning 延后关闭分支不释放，避免关掉等待
	// 终止签名回填的 thinking 块）
	if evt.Item.Type == "web_search_call" && evt.Item.Status == "completed" {
		return append(resToAnthReleaseGuardHeld(state), resToAnthHandleWebSearchDone(evt, state)...)
	}
	// The native tool_search_call carries its arguments only on done.
	if evt.Item.Type == "tool_search_call" {
		return append(resToAnthReleaseGuardHeld(state), resToAnthHandleToolSearchDone(evt, state)...)
	}

	// Capture encrypted_content on reasoning item done (often only present here).
	if evt.Item.Type == "reasoning" {
		if sig := strings.TrimSpace(evt.Item.EncryptedContent); sig != "" {
			state.PendingThinkingSignature = sig
		} else if strings.TrimSpace(state.PendingThinkingSignature) == "" &&
			state.ContentBlockOpen && state.CurrentBlockType == "thinking" &&
			resToAnthOutputItemMatchesCurrentBlock(evt, state) {
			// FORK-ANCHOR: mtr-thinking-terminal-signature-backfill-defer（二开：done 无签名时延后关闭 thinking 块，
			// 等终止 output 的真 encrypted_content 回填，或由下一事件/收尾关闭）
			return nil
		}
	}

	var events []AnthropicStreamEvent
	// FORK-ANCHOR: mtr-tool-args-backfill-item-done（二开：output_item.done 携带完整参数时补发 input_json_delta）
	if evt.Item.Type == "function_call" || evt.Item.Type == "custom_tool_call" {
		events = append(events, resToAnthBackfillToolArgsOnItemDone(evt, state)...)
	}
	// FORK-ANCHOR: mtr-low-item-done-release-guard（二开：N1 — 通用关块路径先释放守卫
	// 滞留缓冲再关块；释放放在参数回填之后，避免释放开关块打断回填）
	events = append(events, resToAnthReleaseGuardHeld(state)...)
	if state.ContentBlockOpen {
		events = append(events, closeCurrentBlock(state)...)
	}
	return events
}

// FORK-ANCHOR: mtr-output-item-matches-current-block（二开：判断 output_item 是否对应当前打开的块，优先 output_index 映射，缺失时按记录的 item id 兜底）
func resToAnthOutputItemMatchesCurrentBlock(evt *ResponsesStreamEvent, state *ResponsesEventToAnthropicState) bool {
	if evt == nil || evt.Item == nil {
		return false
	}
	if blockIdx, ok := state.OutputIndexToBlockIdx[evt.OutputIndex]; ok && blockIdx == state.ContentBlockIndex {
		return true
	}
	if evt.Item.ID == "" {
		return false
	}
	switch state.CurrentBlockType {
	case "tool_use":
		return state.currentToolItemID == evt.Item.ID
	case "thinking":
		return state.currentThinkingItemID == evt.Item.ID
	}
	return false
}

// FORK-ANCHOR: mtr-tool-args-backfill-item-done-helper（二开：done-only 工具参数回填，归一为合法 JSON 对象）
func resToAnthBackfillToolArgsOnItemDone(evt *ResponsesStreamEvent, state *ResponsesEventToAnthropicState) []AnthropicStreamEvent {
	if !state.ContentBlockOpen || state.CurrentBlockType != "tool_use" || state.CurrentToolHadDelta {
		return nil
	}
	if evt.Item.Type != "function_call" && evt.Item.Type != "custom_tool_call" {
		return nil
	}
	if !resToAnthOutputItemMatchesCurrentBlock(evt, state) {
		return nil
	}
	raw := ""
	switch evt.Item.Type {
	case "function_call":
		raw = evt.Item.Arguments
	case "custom_tool_call":
		raw = evt.Item.Input
	}
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	normalized := anthropicToolUseInput(evt.Item.Type, evt.Item.Name, raw)
	if len(normalized) == 0 {
		return nil
	}
	state.CurrentToolHadDelta = true
	state.CurrentToolArgs = string(normalized)
	idx := state.ContentBlockIndex
	return []AnthropicStreamEvent{{
		Type:  "content_block_delta",
		Index: &idx,
		Delta: &AnthropicDelta{
			Type:        "input_json_delta",
			PartialJSON: string(normalized),
		},
	}}
}

// resToAnthHandleWebSearchDone converts an OpenAI web_search_call output item
// into Anthropic server_tool_use + web_search_tool_result content block pairs.
// This allows Claude Code to count the searches performed.
func resToAnthHandleWebSearchDone(evt *ResponsesStreamEvent, state *ResponsesEventToAnthropicState) []AnthropicStreamEvent {
	var events []AnthropicStreamEvent
	events = append(events, closeCurrentBlock(state)...)

	toolUseID := "srvtoolu_" + evt.Item.ID
	query := ""
	if evt.Item.Action != nil {
		query = evt.Item.Action.Query
	}
	inputJSON, _ := json.Marshal(map[string]string{"query": query})

	// Emit server_tool_use block (start + stop).
	idx1 := state.ContentBlockIndex
	events = append(events, AnthropicStreamEvent{
		Type:  "content_block_start",
		Index: &idx1,
		ContentBlock: &AnthropicContentBlock{
			Type:  "server_tool_use",
			ID:    toolUseID,
			Name:  "web_search",
			Input: inputJSON,
		},
	})
	events = append(events, AnthropicStreamEvent{
		Type:  "content_block_stop",
		Index: &idx1,
	})
	state.ContentBlockIndex++

	// Emit web_search_tool_result block (start + stop).
	idx2 := state.ContentBlockIndex
	events = append(events, AnthropicStreamEvent{
		Type:  "content_block_start",
		Index: &idx2,
		ContentBlock: &AnthropicContentBlock{
			Type:      "web_search_tool_result",
			ToolUseID: toolUseID,
			Content:   webSearchCallResults(evt.Item),
		},
	})
	events = append(events, AnthropicStreamEvent{
		Type:  "content_block_stop",
		Index: &idx2,
	})
	state.ContentBlockIndex++

	return events
}

// resToAnthRecoverTerminalText emits assistant text that only ever appeared in
// the terminal response payload, which some streams populate without sending
// any output_text event.
//
// Recover each kind only if none of it reached the client. Streamed events and the
// terminal output array carry no guaranteed common identity, so reconciling
// them part by part risks repeating an answer the client already has, which is
// worse than leaving a partially streamed response as it is.
func resToAnthRecoverTerminalText(evt *ResponsesStreamEvent, state *ResponsesEventToAnthropicState) []AnthropicStreamEvent {
	if evt.Response == nil {
		return nil
	}

	held := resToAnthGuardHeld(state)
	textDelivered, refusalDelivered := state.textDelivered, state.refusalDelivered
	var events []AnthropicStreamEvent
	reconciled := false
	for outputIndex, item := range evt.Response.Output {
		if item.Type != "message" {
			continue
		}
		for contentIndex, content := range item.Content {
			refusal := content.Type == "refusal"
			if (refusal && refusalDelivered) || (!refusal && textDelivered) {
				continue
			}
			part := responsesTextPart{OutputIndex: outputIndex, ContentIndex: contentIndex, Refusal: refusal}
			// FORK-ANCHOR: mtr-low-recover-reconcile-guard（二开：MR-02 — 终止载荷同样在
			// 重喂前对账守卫滞留缓冲：片段是首个文本载荷的前缀时静默清空守卫让载荷
			// 重新路由，否则按边界语义释放片段）
			if !reconciled && held != "" {
				reconciled = true
				if strings.HasPrefix(anthropicMessageText(content), held) {
					resToAnthResetGuard(state)
				} else {
					events = append(events, resToAnthReleaseGuardHeld(state)...)
				}
			}
			events = append(events, resToAnthEmitText(anthropicMessageText(content), part, state)...)
		}
	}
	if len(events) > 0 {
		events = append(events, closeCurrentBlock(state)...)
	}
	return events
}

func resToAnthHandleCompleted(evt *ResponsesStreamEvent, state *ResponsesEventToAnthropicState) []AnthropicStreamEvent {
	if state.MessageStopSent {
		return nil
	}

	// FORK-ANCHOR: mtr-thinking-terminal-signature-backfill-completed（二开：关闭 thinking 块前用终止 output 的真 encrypted_content 回填签名）
	resToAnthBackfillThinkingSignatureFromTerminal(evt, state)

	var events []AnthropicStreamEvent
	events = append(events, closeCurrentBlock(state)...)
	events = append(events, resToAnthRecoverTerminalText(evt, state)...)
	// FORK-ANCHOR: mtr-low-completed-release-guard（二开：MR-02/N1 — 终止恢复之后仍滞留的
	// 守卫缓冲必须在消息结束前释放：Finalize 在 message_stop 之后不再做事，滞留片段
	// 否则会永远到不了客户端（丢失）；释放可能开块，开出的块随后关闭）
	if heldEvents := resToAnthReleaseGuardHeld(state); len(heldEvents) > 0 {
		events = append(events, heldEvents...)
		events = append(events, closeCurrentBlock(state)...)
	}

	stopReason := responsesStatusToAnthropicStopReason(evt.Response, state.HasToolCall, state.refused)
	if evt.Usage != nil {
		usage := anthropicUsageFromResponsesUsage(evt.Usage)
		state.InputTokens = usage.InputTokens
		state.OutputTokens = usage.OutputTokens
		state.CacheReadInputTokens = usage.CacheReadInputTokens
		state.CacheCreationInputTokens = usage.CacheCreationInputTokens
	}
	if evt.Response != nil && evt.Response.Usage != nil {
		usage := anthropicUsageFromResponsesUsage(evt.Response.Usage)
		state.InputTokens = usage.InputTokens
		state.OutputTokens = usage.OutputTokens
		state.CacheReadInputTokens = usage.CacheReadInputTokens
		state.CacheCreationInputTokens = usage.CacheCreationInputTokens
	}

	events = append(events,
		AnthropicStreamEvent{
			Type: "message_delta",
			Delta: &AnthropicDelta{
				StopReason: stopReason,
			},
			Usage: &AnthropicUsage{
				InputTokens:                     state.InputTokens,
				OutputTokens:                    state.OutputTokens,
				CacheReadInputTokens:            state.CacheReadInputTokens,
				CacheCreationInputTokens:        state.CacheCreationInputTokens,
				CacheCreationInputTokensPresent: true,
				CacheReadInputTokensPresent:     true,
			},
		},
		AnthropicStreamEvent{Type: "message_stop"},
	)
	state.MessageStopSent = true
	return events
}

// FORK-ANCHOR: mtr-thinking-terminal-signature-backfill-helper（二开：按 output_index 映射或 reasoning item id，从终止 output 回填当前 thinking 块的真签名）
func resToAnthBackfillThinkingSignatureFromTerminal(evt *ResponsesStreamEvent, state *ResponsesEventToAnthropicState) {
	if evt == nil || evt.Response == nil || !state.ContentBlockOpen || state.CurrentBlockType != "thinking" ||
		strings.TrimSpace(state.PendingThinkingSignature) != "" {
		return
	}
	for outputIndex, item := range evt.Response.Output {
		if item.Type != "reasoning" {
			continue
		}
		sig := strings.TrimSpace(item.EncryptedContent)
		if sig == "" {
			continue
		}
		if blockIdx, ok := state.OutputIndexToBlockIdx[outputIndex]; ok && blockIdx == state.ContentBlockIndex {
			state.PendingThinkingSignature = sig
			return
		}
		if state.currentThinkingItemID != "" && item.ID == state.currentThinkingItemID {
			state.PendingThinkingSignature = sig
			return
		}
	}
}

// FORK-ANCHOR: mtr-tool-args-stream-repair-helper（二开：计算截断工具参数缺失的后缀；仅在修复串以已发送内容为前缀且拼接后合法时返回）
func resToAnthRepairTruncatedToolArgsSuffix(raw string) (string, bool) {
	if raw == "" || json.Valid([]byte(raw)) {
		return "", false
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	repaired, ok := repairTruncatedToolArguments(raw)
	if !ok {
		return "", false
	}
	if len(repaired) <= len(trimmed) || !strings.HasPrefix(repaired, trimmed) {
		return "", false
	}
	suffix := repaired[len(trimmed):]
	if suffix == "" || !json.Valid([]byte(raw+suffix)) {
		return "", false
	}
	return suffix, true
}

// FORK-ANCHOR: mtr-tool-args-stream-repair-normalize-helper（二开：done-only 工具参数的合法化：合法对象原样、可修复的截断 JSON 取修复结果、否则回退 {}）
func resToAnthNormalizeDoneToolArguments(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "{}"
	}
	if strings.HasPrefix(trimmed, "{") && json.Valid([]byte(trimmed)) {
		return raw
	}
	if strings.HasPrefix(trimmed, "{") {
		if repaired, ok := repairTruncatedToolArguments(raw); ok {
			repairedTrimmed := strings.TrimSpace(repaired)
			if strings.HasPrefix(repairedTrimmed, "{") && json.Valid([]byte(repairedTrimmed)) {
				return repairedTrimmed
			}
		}
	}
	return "{}"
}

func closeCurrentBlock(state *ResponsesEventToAnthropicState) []AnthropicStreamEvent {
	if !state.ContentBlockOpen {
		return nil
	}
	idx := state.ContentBlockIndex
	var events []AnthropicStreamEvent
	if state.CurrentBlockType == "thinking" {
		// FORK-ANCHOR: responses-anthropic-empty-thinking-no-synthetic-sig（二开：空正文且无真签名的 thinking 块不补合成签名）
		// Emit signature_delta before stop so Claude clients retain encrypted
		// reasoning for the next turn (required for Grok multi-turn cache).
		// 只有持有真实 encrypted_content 签名或收到过非空白思考正文时才发签名；
		// 空正文块不再伪造合成签名（与 native / CC 路径空块不补签约定一致）。
		sig := strings.TrimSpace(state.PendingThinkingSignature)
		if sig != "" || state.currentThinkingHasText {
			if sig == "" {
				sig = responsesBridgeSyntheticThinkingSignature
			}
			events = append(events, AnthropicStreamEvent{
				Type:  "content_block_delta",
				Index: &idx,
				Delta: &AnthropicDelta{
					Type:      "signature_delta",
					Signature: sig,
				},
			})
		}
		state.PendingThinkingSignature = ""
		state.currentThinkingHasText = false
	}
	// FORK-ANCHOR: mtr-tool-args-stream-repair-close（二开：非 Read tool_use 关闭前校验累积参数，可补缀的截断 JSON 在 stop 前补发缺失后缀）
	if state.CurrentBlockType == "tool_use" && state.CurrentToolName != "Read" && state.CurrentToolHadDelta {
		if suffix, ok := resToAnthRepairTruncatedToolArgsSuffix(state.CurrentToolArgs); ok {
			events = append(events, AnthropicStreamEvent{
				Type:  "content_block_delta",
				Index: &idx,
				Delta: &AnthropicDelta{
					Type:        "input_json_delta",
					PartialJSON: suffix,
				},
			})
		}
	}
	state.ContentBlockOpen = false
	state.ContentBlockIndex++
	state.CurrentToolName = ""
	state.CurrentToolArgs = ""
	state.currentToolArgsBuffer = nil
	state.currentToolArgsValidation = nil
	state.CurrentToolHadDelta = false
	state.currentThinkingHasText = false
	// FORK-ANCHOR: mtr-close-reset-item-ids（二开：关闭块时重置 item id 追踪）
	state.currentToolItemID = ""
	state.currentThinkingItemID = ""
	events = append(events, AnthropicStreamEvent{
		Type:  "content_block_stop",
		Index: &idx,
	})
	return events
}
