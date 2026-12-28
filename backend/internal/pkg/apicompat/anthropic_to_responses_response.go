package apicompat

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
)

// ---------------------------------------------------------------------------
// Non-streaming: AnthropicResponse → ResponsesResponse
// ---------------------------------------------------------------------------

const anthropicThinkingEnvelopePrefix = "anthropic-thinking-v1:"

func encodeAnthropicThinking(block AnthropicContentBlock) string {
	// Only fields belonging to the signed thinking block are retained.
	payload, _ := json.Marshal(struct {
		Type      string `json:"type"`
		Thinking  string `json:"thinking"`
		Signature string `json:"signature,omitempty"`
		Data      string `json:"data,omitempty"`
	}{block.Type, block.Thinking, block.Signature, block.Data})
	return anthropicThinkingEnvelopePrefix + base64.RawStdEncoding.EncodeToString(payload)
}

func anthropicCacheCreationInputTokens(usage AnthropicUsage) int {
	if usage.CacheCreationInputTokens > 0 {
		return max(usage.CacheCreationInputTokens, 0)
	}
	if usage.CacheCreation != nil && (usage.CacheCreation.Ephemeral5mInputTokens != nil || usage.CacheCreation.Ephemeral1hInputTokens != nil) {
		cacheCreationTokens := 0
		if usage.CacheCreation.Ephemeral5mInputTokens != nil {
			cacheCreationTokens += max(*usage.CacheCreation.Ephemeral5mInputTokens, 0)
		}
		if usage.CacheCreation.Ephemeral1hInputTokens != nil {
			cacheCreationTokens += max(*usage.CacheCreation.Ephemeral1hInputTokens, 0)
		}
		return cacheCreationTokens
	}
	return max(usage.CacheCreationInputTokens, 0)
}

// decodeAnthropicThinking reverses encodeAnthropicThinking. The caller checks
// the envelope prefix; signature validity stays with the upstream.
func decodeAnthropicThinking(encrypted string) (AnthropicContentBlock, error) {
	raw, err := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(encrypted, anthropicThinkingEnvelopePrefix))
	if err != nil {
		return AnthropicContentBlock{}, fmt.Errorf("invalid Anthropic thinking envelope: %w", err)
	}
	var block AnthropicContentBlock
	if err := json.Unmarshal(raw, &block); err != nil {
		return AnthropicContentBlock{}, fmt.Errorf("invalid Anthropic thinking block: %w", err)
	}
	if (block.Type != "thinking" || block.Signature == "") && (block.Type != "redacted_thinking" || block.Data == "") {
		return AnthropicContentBlock{}, fmt.Errorf("invalid Anthropic signed thinking block")
	}
	return block, nil
}

// AnthropicToResponsesResponse converts an Anthropic Messages response into a
// Responses API response. This is the reverse of ResponsesToAnthropic and
// enables Anthropic upstream responses to be returned in OpenAI Responses format.
func AnthropicToResponsesResponse(resp *AnthropicResponse) *ResponsesResponse {
	id := resp.ID
	if id == "" {
		id = generateResponsesID()
	}

	// Anthropic responses carry no creation timestamp, so stamp now — the same
	// synthesize-what-the-client-requires rule the generated id above follows.
	out := &ResponsesResponse{
		ID:        id,
		Object:    "response",
		CreatedAt: time.Now().Unix(),
		Model:     resp.Model,
	}

	var outputs []ResponsesOutput
	var msgParts []ResponsesContentPart
	// tagReasoning 收集正文标签里搬出的思考项，循环结束后插到 message 项之前。
	var tagReasoning []ResponsesOutput

	for _, block := range resp.Content {
		switch block.Type {
		case "thinking", "redacted_thinking":
			// FORK-ANCHOR: responses-anthropic-message-block-order（二开：thinking 块前先结算已累积的
			// text 部分，与流式及 tool_use 分支一致，text→thinking→text 输出顺序不再失真）
			if len(msgParts) > 0 {
				outputs = append(outputs, ResponsesOutput{
					Type:    "message",
					ID:      generateItemID(),
					Role:    "assistant",
					Content: msgParts,
					Status:  "completed",
				})
				msgParts = nil
			}
			// FORK-ANCHOR: thinking-signature-envelope-wide-gating（二开：不再限定模型清单，任一模型返回非空签名/密文即封信封；
			// 上游 0.2.32 改为 claude.PreservesThinkingSignatures 限定 7 模型，宽判是其超集，5.6 行为已覆盖，保留二开）
			if block.Signature != "" || block.Data != "" {
				item := ResponsesOutput{Type: "reasoning", ID: generateItemID(), EncryptedContent: encodeAnthropicThinking(block)}
				if block.Thinking != "" {
					item.Summary = []ResponsesSummary{{Type: "summary_text", Text: block.Thinking}}
				}
				outputs = append(outputs, item)
				continue
			}
			if block.Thinking != "" {
				outputs = append(outputs, ResponsesOutput{
					Type: "reasoning",
					ID:   generateItemID(),
					Summary: []ResponsesSummary{{
						Type: "summary_text",
						Text: block.Thinking,
					}},
				})
			}
		case "text":
			// FORK-ANCHOR: cc-anthropic-bridge-thinking-tag-guard（二开：正文中以
			// <thinking>/<think>/<analysis>/<reasoning> 标签开头的思考内容改道进入
			// reasoning 通道，不再作为可见 output_text 返回）
			visibleText, leakedThinking := ccSplitThinkingTagsFromText(block.Text)
			for _, thinkingText := range leakedThinking {
				tagReasoning = append(tagReasoning, ResponsesOutput{
					Type:    "reasoning",
					ID:      generateItemID(),
					Summary: []ResponsesSummary{{Type: "summary_text", Text: thinkingText}},
				})
			}
			// FORK-ANCHOR: cm-anthropic-responses-text-citations-annotations（二开：text 块
			// citations 里带 url 的 web_search_result_location 转成 url_citation 注解挂到
			// output_text part；无 url 的类型与定位不到 cited_text 的跳过）
			annotations := anthropicTextCitationAnnotations(block.Citations, visibleText)
			// FORK-ANCHOR: thinking-signature-envelope-wide-gating（二开直出分支原覆盖 5 个 5.5/5.2 模型；
			// 吸收上游 0.2.32：直出条件改用 claude.PreservesThinkingSignatures，并入 opus/sonnet 5.6，
			// 5.6 的 text 块同样独立成 message 直出，annotations 保留二开形态）
			if claude.PreservesThinkingSignatures(resp.Model) && visibleText != "" {
				outputs = append(outputs, ResponsesOutput{Type: "message", ID: generateItemID(), Role: "assistant", Status: "completed", Content: []ResponsesContentPart{{Type: "output_text", Text: visibleText, Annotations: annotations}}})
				continue
			}
			if visibleText != "" {
				if len(msgParts) > 0 {
					// FORK-ANCHOR: responses-anthropic-message-block-order（二开：按 content 块顺序原地结算 message 项，text 不再被排到 function_call 之后）
					outputs = append(outputs, ResponsesOutput{
						Type:    "message",
						ID:      generateItemID(),
						Role:    "assistant",
						Content: msgParts,
						Status:  "completed",
					})
					msgParts = nil
				}
				msgParts = append(msgParts, ResponsesContentPart{
					Type:        "output_text",
					Text:        visibleText,
					Annotations: annotations,
				})
			}
		// FORK-ANCHOR: cm-anthropic-responses-server-tool-use-item（二开：非流式 server_tool_use
		// 映射为 web_search_call 输出项；先结算已累积的 text 部分，与 tool_use 分支一致。
		// 仅 legacy web_search 工具名识别，其它 server 工具忽略。）
		case "server_tool_use":
			if isLegacyWebSearchToolName(block.Name) {
				if len(msgParts) > 0 {
					outputs = append(outputs, ResponsesOutput{
						Type:    "message",
						ID:      generateItemID(),
						Role:    "assistant",
						Content: msgParts,
						Status:  "completed",
					})
					msgParts = nil
				}
				var inputMap map[string]any
				if len(block.Input) > 0 {
					_ = json.Unmarshal(block.Input, &inputMap)
				}
				outputs = append(outputs, ResponsesOutput{
					Type:   "web_search_call",
					ID:     legacyWebSearchCallID(block.ID, len(outputs)),
					Status: "completed",
					Action: &WebSearchAction{
						Type:  "search",
						Query: legacyWebSearchQuery(inputMap),
					},
				})
			}

		case "tool_use":
			// FORK-ANCHOR: responses-anthropic-message-block-order（二开：遇到 tool_use 前先结算已累积的 text 部分）
			if len(msgParts) > 0 {
				outputs = append(outputs, ResponsesOutput{
					Type:    "message",
					ID:      generateItemID(),
					Role:    "assistant",
					Content: msgParts,
					Status:  "completed",
				})
				msgParts = nil
			}
			args := "{}"
			if len(block.Input) > 0 {
				args = string(block.Input)
			}
			// FORK-ANCHOR: responses-anthropic-empty-tool-use-id-fallback（二开：空 tool_use.id 用 anthropicToolUseID 生成非空唯一 call_id）
			outputs = append(outputs, ResponsesOutput{
				Type:      "function_call",
				ID:        generateItemID(),
				CallID:    toResponsesCallID(anthropicToolUseID(block.ID)),
				Name:      block.Name,
				Arguments: args,
				Status:    "completed",
			})

		// FORK-ANCHOR: cm-anthropic-responses-web-search-result-sources（二开：非流式
		// web_search_tool_result 的结果 sources 并入前一个 web_search_call 项的
		// Action.Sources；未配对的结果忽略。）
		case "web_search_tool_result":
			for i := len(outputs) - 1; i >= 0; i-- {
				if outputs[i].Type != "web_search_call" || outputs[i].Action == nil {
					continue
				}
				var contentRaw any
				if len(block.Content) > 0 {
					_ = json.Unmarshal(block.Content, &contentRaw)
				}
				if sources := legacyWebSearchSources(contentRaw); len(sources) > 0 {
					outputs[i].Action.Sources = sources
				}
				break
			}
		}
	}

	// Tag-derived reasoning items always precede every message item: the
	// Responses wire format expects reasoning → assistant text.
	if len(tagReasoning) > 0 {
		insertAt := len(outputs)
		for i := range outputs {
			if outputs[i].Type == "message" {
				insertAt = i
				break
			}
		}
		merged := make([]ResponsesOutput, 0, len(outputs)+len(tagReasoning))
		merged = append(merged, outputs[:insertAt]...)
		merged = append(merged, tagReasoning...)
		merged = append(merged, outputs[insertAt:]...)
		outputs = merged
	}

	// Assemble message output item from text parts
	if len(msgParts) > 0 {
		outputs = append(outputs, ResponsesOutput{
			Type:    "message",
			ID:      generateItemID(),
			Role:    "assistant",
			Content: msgParts,
			Status:  "completed",
		})
	}

	stopReason := AnthropicStopReasonString(resp.StopReason)
	// FORK-ANCHOR: anthropic-refusal-stop-reason-mapping（二开：Anthropic stop_reason=refusal
	// 映射为 Responses incomplete + content_filter，避免经 Responses→Chat 变成 finish_reason=stop；
	// 上游 0.2.33 已在 anthropicResponsesStreamTerminalState 同源实现该映射，fork 旧版映射函数已删除）
	out.Status, out.IncompleteDetails = anthropicResponsesStreamTerminalState(stopReason)

	if len(outputs) == 0 {
		if stopReason == "refusal" {
			outputs = []ResponsesOutput{}
		} else {
			outputs = append(outputs, ResponsesOutput{
				Type:    "message",
				ID:      generateItemID(),
				Role:    "assistant",
				Content: []ResponsesContentPart{{Type: "output_text", Text: ""}},
				Status:  "completed",
			})
		}
	}
	out.Output = outputs

	// Usage
	// Anthropic's input_tokens excludes cache_read/cache_creation, while OpenAI
	// Responses' input_tokens is the total including cached tokens. Add them back
	// when converting so downstream consumers see OpenAI semantics.
	cacheCreationTokens := anthropicCacheCreationInputTokens(resp.Usage)
	totalInputTokens := resp.Usage.InputTokens +
		resp.Usage.CacheReadInputTokens +
		cacheCreationTokens
	out.Usage = &ResponsesUsage{
		InputTokens:              totalInputTokens,
		OutputTokens:             resp.Usage.OutputTokens,
		TotalTokens:              totalInputTokens + resp.Usage.OutputTokens,
		CacheCreationInputTokens: cacheCreationTokens,
	}
	if resp.Usage.CacheReadInputTokens > 0 {
		out.Usage.InputTokensDetails = &ResponsesInputTokensDetails{
			CachedTokens: resp.Usage.CacheReadInputTokens,
		}
	}
	if details := resp.Usage.OutputTokensDetails; details != nil {
		out.Usage.OutputTokensDetails = responsesReasoningTokensDetails(details.ThinkingTokens, resp.Usage.OutputTokens)
	}

	return out
}

// responsesReasoningTokensDetails reports Anthropic thinking tokens as
// Responses reasoning_tokens, bounded by the output total they belong to.
// Returns nil when there is nothing to report.
func responsesReasoningTokensDetails(thinkingTokens, outputTokens int) *ResponsesOutputTokensDetails {
	reasoningTokens := min(max(thinkingTokens, 0), max(outputTokens, 0))
	if reasoningTokens == 0 {
		return nil
	}
	return &ResponsesOutputTokensDetails{ReasoningTokens: reasoningTokens}
}

// FORK-ANCHOR: cm-anthropic-responses-text-citations-annotations（二开：Anthropic citations
// 条目（citations_delta 的 citation 与 text 块 citations 数组元素同形））
type anthropicWebSearchCitation struct {
	Type      string `json:"type"`
	URL       string `json:"url"`
	Title     string `json:"title"`
	CitedText string `json:"cited_text"`
}

// FORK-ANCHOR: cm-anthropic-responses-text-citations-annotations（二开：非流式 text 块
// citations → url_citation 注解数组。仅接受带非空 url 的 web_search_result_location；
// char_location 等无 url 类型、空 cited_text 与正文定位不到的条目跳过。解析失败返回 nil。）
func anthropicTextCitationAnnotations(raw json.RawMessage, text string) []ResponsesAnnotation {
	if len(raw) == 0 {
		return nil
	}
	var citations []anthropicWebSearchCitation
	if err := json.Unmarshal(raw, &citations); err != nil {
		return nil
	}
	var out []ResponsesAnnotation
	for _, citation := range citations {
		if annotation, ok := anthropicWebSearchCitationAnnotation(citation, text); ok {
			out = append(out, annotation)
		}
	}
	return out
}

// FORK-ANCHOR: cm-anthropic-responses-citations-delta-url-citation（二开：单条 citation →
// url_citation 注解。偏移按 cited_text 在正文中的位置换算成 rune 偏移（与 gemini grounding
// 的字节→rune 换算同语义）；类型不符、url 为空、cited_text 为空或定位不到返回 ok=false。）
func anthropicWebSearchCitationAnnotation(citation anthropicWebSearchCitation, text string) (ResponsesAnnotation, bool) {
	url := strings.TrimSpace(citation.URL)
	if citation.Type != "web_search_result_location" || url == "" || citation.CitedText == "" {
		return ResponsesAnnotation{}, false
	}
	byteIdx := strings.Index(text, citation.CitedText)
	if byteIdx < 0 {
		return ResponsesAnnotation{}, false
	}
	start := utf8.RuneCountInString(text[:byteIdx])
	return ResponsesAnnotation{
		Type:       "url_citation",
		URL:        url,
		Title:      citation.Title,
		StartIndex: start,
		EndIndex:   start + utf8.RuneCountInString(citation.CitedText),
	}, true
}

// ---------------------------------------------------------------------------
// Streaming: AnthropicStreamEvent → []ResponsesStreamEvent (stateful converter)
// ---------------------------------------------------------------------------

// AnthropicEventToResponsesState tracks state for converting a sequence of
// Anthropic SSE events into Responses SSE events.
type AnthropicEventToResponsesState struct {
	ResponseID     string
	Model          string
	Created        int64
	SequenceNumber int

	// CreatedSent tracks whether response.created has been emitted.
	CreatedSent bool
	// CompletedSent tracks whether the terminal event has been emitted.
	CompletedSent bool

	// Current output tracking
	OutputIndex     int
	CurrentItemID   string
	CurrentItemType string // "message" | "function_call" | "reasoning"

	// For message output: accumulate text parts
	ContentIndex int
	// TextAccum accumulates the current text part so that output_text.done and
	// content_part.done can carry the full text (deltas carry increments only).
	TextAccum string

	// FORK-ANCHOR: cm-anthropic-responses-citations-delta-url-citation（二开：累计可见文本，
	// 供 citations_delta 按 cited_text 定位并计算注解偏移；text 块 content_block_start 重置，
	// anthToResEmitTextSpan 追加可见 span，守卫改道 reasoning 的部分不计入）
	visibleText       string
	visibleTextBuffer *strings.Builder

	// textGuard 把正文里的 <thinking> 等标签内容搬进 reasoning 通道。
	// FORK-ANCHOR: cc-anthropic-bridge-thinking-tag-guard（Anthropic 上游 → Responses 客户端）
	textGuard ccTextGuard

	// For function_call: track per-output info
	CurrentCallID string
	CurrentName   string

	// Content of the currently open item, folded into Outputs when it closes.
	CurrentContent     []ResponsesContentPart // message
	CurrentAnnotations []ResponsesAnnotation  // current open output_text part
	textPartOpen       bool
	CurrentArgs        string // function_call
	CurrentSummary     string // reasoning
	// SummaryPartOpen: the reasoning item's summary part was announced (reasoning_summary_part.added) and is not closed yet.
	// Strict clients reject summary text for a part that was never added.
	SummaryPartOpen            bool
	CurrentThinking            AnthropicContentBlock
	PreserveThinkingSignatures bool
	textAccumBuffer            *strings.Builder
	currentArgsBuffer          *strings.Builder
	currentSummaryBuffer       *strings.Builder
	currentSignatureBuffer     *strings.Builder

	// PendingToolInput holds tool arguments that arrived complete on
	// content_block_start instead of as input_json_delta. It is only consumed at
	// content_block_stop, and only when no delta ever arrived, so a canonical
	// Anthropic stream keeps its exact event sequence.
	PendingToolInput string

	// FORK-ANCHOR: cm-anthropic-responses-web-search-result-stream-pairing（二开：尚未配对的
	// web_search_call 项（按到达顺序）。web_search_tool_result 按 tool_use_id 配对后并入
	// sources 一次性发射；未配对的在 message_stop/finalize 冲刷。）
	pendingWebSearchCalls []pendingWebSearchCall

	// Outputs accumulates every closed output item so that response.completed
	// can carry the full output list. The OpenAI SDK's get_final_response()
	// parses the terminal event's response directly; without this, clients see
	// an empty output_text.
	Outputs []ResponsesOutput

	// Usage from message_start / message_delta. InputTokens here follows
	// Anthropic semantics (excludes cached tokens); they are added back when
	// emitting the OpenAI Responses usage.
	InputTokens              int
	OutputTokens             int
	ReasoningTokens          int // output_tokens_details.thinking_tokens; a reported value (even 0) replaces the previous one
	CacheReadInputTokens     int
	CacheCreationInputTokens int
	CacheCreation            AnthropicCacheCreation

	cacheCreationInputTokensPresent     bool
	cacheCreationInputTokensFromDetails bool

	StopReason string
}

// FORK-ANCHOR: cm-anthropic-responses-web-search-result-stream-pairing（二开：等待配对的
// web_search_call 项。Item 是待发射的完整输出项；BlockID 是 server_tool_use 的原始 id
// （srvtoolu_...），供 web_search_tool_result 的 tool_use_id 配对。）
type pendingWebSearchCall struct {
	Item    ResponsesOutput
	BlockID string
}

// NewAnthropicEventToResponsesState returns an initialised stream state.
func NewAnthropicEventToResponsesState() *AnthropicEventToResponsesState {
	return &AnthropicEventToResponsesState{
		Created: time.Now().Unix(),
	}
}

func (state *AnthropicEventToResponsesState) mergeCacheCreationUsage(usage AnthropicUsage) {
	if usage.HasCacheCreationInputTokens() && (usage.CacheCreationInputTokens > 0 || state.CacheCreationInputTokens <= 0) {
		state.CacheCreationInputTokens = max(usage.CacheCreationInputTokens, 0)
		state.cacheCreationInputTokensPresent = true
		state.cacheCreationInputTokensFromDetails = false
	}
	if usage.CacheCreation != nil {
		if usage.CacheCreation.Ephemeral5mInputTokens != nil {
			tokens := max(*usage.CacheCreation.Ephemeral5mInputTokens, 0)
			state.CacheCreation.Ephemeral5mInputTokens = &tokens
		}
		if usage.CacheCreation.Ephemeral1hInputTokens != nil {
			tokens := max(*usage.CacheCreation.Ephemeral1hInputTokens, 0)
			state.CacheCreation.Ephemeral1hInputTokens = &tokens
		}
	}
	if (!state.cacheCreationInputTokensPresent || state.cacheCreationInputTokensFromDetails || state.CacheCreationInputTokens <= 0) && (state.CacheCreation.Ephemeral5mInputTokens != nil || state.CacheCreation.Ephemeral1hInputTokens != nil) {
		state.CacheCreationInputTokens = anthropicCacheCreationInputTokens(AnthropicUsage{CacheCreation: &state.CacheCreation})
		state.cacheCreationInputTokensFromDetails = true
	}
}

// AnthropicEventToResponsesEvents converts a single Anthropic SSE event into
// zero or more Responses SSE events, updating state as it goes.
func AnthropicEventToResponsesEvents(
	evt *AnthropicStreamEvent,
	state *AnthropicEventToResponsesState,
) []ResponsesStreamEvent {
	// FORK-ANCHOR: responses-anthropic-terminal-guard（二开：终态（response.completed/incomplete）之后
	// 上游晚到的事件一律抑制，保证 Responses 流终止事件后不再有任何事件）
	if state.CompletedSent {
		return nil
	}
	switch evt.Type {
	case "message_start":
		return anthToResHandleMessageStart(evt, state)
	case "content_block_start":
		// FORK-ANCHOR: responses-anthropic-created-before-item（二开：缺 message_start 时开 item 前先补 response.created，
		// Responses 要求首个事件是 response.created）
		return append(ensureResponsesCreated(state), anthToResHandleContentBlockStart(evt, state)...)
	case "content_block_delta":
		return anthToResHandleContentBlockDelta(evt, state)
	case "content_block_stop":
		return anthToResHandleContentBlockStop(evt, state)
	case "message_delta":
		return anthToResHandleMessageDelta(evt, state)
	case "message_stop":
		return anthToResHandleMessageStop(state)
	default:
		return nil
	}
}

// ensureResponsesCreated 在 response.created 尚未发出时补发一次，并标记已发。
// FORK-ANCHOR: responses-anthropic-created-before-item（二开：缺 message_start 的流补 response.created）
func ensureResponsesCreated(state *AnthropicEventToResponsesState) []ResponsesStreamEvent {
	if state.CreatedSent {
		return nil
	}
	state.CreatedSent = true
	return []ResponsesStreamEvent{makeResponsesCreatedEvent(state)}
}

// AppendTextAnnotations attaches URL citations / annotations to the active or
// most recent assistant message text part and emits response.output_text.annotation.added
// events for streaming clients.
func (state *AnthropicEventToResponsesState) AppendTextAnnotations(annotations []ResponsesAnnotation) []ResponsesStreamEvent {
	if state == nil || len(annotations) == 0 {
		return nil
	}

	var events []ResponsesStreamEvent
	if state.CurrentItemType == "message" && state.textPartOpen {
		baseIdx := len(state.CurrentAnnotations)
		for i, ann := range annotations {
			annCopy := ann
			state.CurrentAnnotations = append(state.CurrentAnnotations, annCopy)
			events = append(events, makeResponsesEvent(state, "response.output_text.annotation.added", &ResponsesStreamEvent{
				OutputIndex:     state.OutputIndex,
				ContentIndex:    state.ContentIndex,
				ItemID:          state.CurrentItemID,
				AnnotationIndex: baseIdx + i,
				Annotation:      &annCopy,
			}))
		}
		return events
	}

	if state.CurrentItemType == "message" {
		for j := len(state.CurrentContent) - 1; j >= 0; j-- {
			if state.CurrentContent[j].Type != "output_text" {
				continue
			}
			baseIdx := len(state.CurrentContent[j].Annotations)
			state.CurrentContent[j].Annotations = append(state.CurrentContent[j].Annotations, annotations...)
			for i, ann := range annotations {
				annCopy := ann
				events = append(events, makeResponsesEvent(state, "response.output_text.annotation.added", &ResponsesStreamEvent{
					OutputIndex:     state.OutputIndex,
					ContentIndex:    j,
					ItemID:          state.CurrentItemID,
					AnnotationIndex: baseIdx + i,
					Annotation:      &annCopy,
				}))
			}
			return events
		}
	}

	// Message item was already closed (e.g. a function_call followed text): attach
	// to the last assistant message's last output_text part so response.completed
	// carries the annotations, and still emit annotation.added events.
	targetOutputIdx := -1
	targetContentIdx := -1
	targetItemID := ""
	baseIdx := 0
	for i := len(state.Outputs) - 1; i >= 0; i-- {
		if state.Outputs[i].Type != "message" {
			continue
		}
		for j := len(state.Outputs[i].Content) - 1; j >= 0; j-- {
			if state.Outputs[i].Content[j].Type == "output_text" {
				targetOutputIdx = i
				targetContentIdx = j
				targetItemID = state.Outputs[i].ID
				baseIdx = len(state.Outputs[i].Content[j].Annotations)
				state.Outputs[i].Content[j].Annotations = append(state.Outputs[i].Content[j].Annotations, annotations...)
				break
			}
		}
		if targetOutputIdx >= 0 {
			break
		}
	}
	if targetOutputIdx < 0 {
		// No assistant output_text part was emitted; do not emit orphan
		// output_text.annotation.added events referencing a nonexistent item.
		return nil
	}
	for i, ann := range annotations {
		annCopy := ann
		events = append(events, makeResponsesEvent(state, "response.output_text.annotation.added", &ResponsesStreamEvent{
			OutputIndex:     targetOutputIdx,
			ContentIndex:    targetContentIdx,
			ItemID:          targetItemID,
			AnnotationIndex: baseIdx + i,
			Annotation:      &annCopy,
		}))
	}
	return events
}

// EmitWebSearchCall closes any currently open output item, emits the lifecycle
// events for a completed web_search_call output item, and records it in Outputs.
func (state *AnthropicEventToResponsesState) EmitWebSearchCall(item ResponsesOutput) []ResponsesStreamEvent {
	if state == nil {
		return nil
	}
	var events []ResponsesStreamEvent
	events = append(events, closeCurrentResponsesItem(state)...)

	if item.Type == "" {
		item.Type = "web_search_call"
	}
	if item.ID == "" {
		item.ID = generateItemID()
	}
	item.Status = "completed"
	outputIdx := state.OutputIndex

	inProgressItem := item
	inProgressItem.Status = "in_progress"
	events = append(events, makeResponsesEvent(state, "response.output_item.added", &ResponsesStreamEvent{
		OutputIndex: outputIdx,
		Item:        &inProgressItem,
	}))
	events = append(events, makeResponsesEvent(state, "response.web_search_call.in_progress", &ResponsesStreamEvent{
		OutputIndex: outputIdx,
		ItemID:      item.ID,
	}))
	events = append(events, makeResponsesEvent(state, "response.web_search_call.searching", &ResponsesStreamEvent{
		OutputIndex: outputIdx,
		ItemID:      item.ID,
	}))
	events = append(events, makeResponsesEvent(state, "response.web_search_call.completed", &ResponsesStreamEvent{
		OutputIndex: outputIdx,
		ItemID:      item.ID,
	}))
	doneItem := item
	events = append(events, makeResponsesEvent(state, "response.output_item.done", &ResponsesStreamEvent{
		OutputIndex: outputIdx,
		Item:        &doneItem,
	}))

	state.Outputs = append(state.Outputs, item)
	state.OutputIndex++
	return events
}

// FinalizeAnthropicResponsesStream emits synthetic termination events if the
// stream ended without a proper message_stop.
func FinalizeAnthropicResponsesStream(state *AnthropicEventToResponsesState) []ResponsesStreamEvent {
	if !state.CreatedSent || state.CompletedSent {
		return nil
	}

	var events []ResponsesStreamEvent

	// Close any open item
	// FORK-ANCHOR: cc-anthropic-bridge-thinking-tag-guard（二开：流结束先释放守卫缓冲，再关当前项）
	events = append(events, anthToResEmitTextSpans(state, state.textGuard.finish())...)
	events = append(events, anthToResFlushOpenTextPart(state)...)
	// FORK-ANCHOR: cm-anthropic-responses-web-search-result-stream-pairing（二开：关当前项前
	// 冲刷未配对的 web_search_call（无 sources），截断流也保证完整输出项）
	events = append(events, anthToResFlushPendingWebSearchCalls(state)...)
	events = append(events, closeCurrentResponsesItem(state)...)

	status, incompleteDetails := anthropicResponsesStreamTerminalState(state.StopReason)
	events = append(events, makeResponsesCompletedEvent(state, status, incompleteDetails))
	state.CompletedSent = true
	return events
}

// FORK-ANCHOR: cm-anthropic-responses-web-search-result-stream-pairing（二开：按到达顺序冲刷
// 全部未配对的 web_search_call（无 sources），经 EmitWebSearchCall 发完整生命周期并进入
// Outputs。message_stop 与 FinalizeAnthropicResponsesStream 共用。）
func anthToResFlushPendingWebSearchCalls(state *AnthropicEventToResponsesState) []ResponsesStreamEvent {
	var events []ResponsesStreamEvent
	for len(state.pendingWebSearchCalls) > 0 {
		pending := state.pendingWebSearchCalls[0]
		state.pendingWebSearchCalls = state.pendingWebSearchCalls[1:]
		events = append(events, state.EmitWebSearchCall(pending.Item)...)
	}
	return events
}

// ResponsesEventToSSE formats a ResponsesStreamEvent as an SSE data line.
func ResponsesEventToSSE(evt ResponsesStreamEvent) (string, error) {
	data, err := json.Marshal(evt)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("event: %s\ndata: %s\n\n", evt.Type, data), nil
}

// --- internal handlers ---

func anthToResHandleMessageStart(evt *AnthropicStreamEvent, state *AnthropicEventToResponsesState) []ResponsesStreamEvent {
	// FORK-ANCHOR: thinking-signature-envelope-wide-gating（二开：信封不再限定模型清单，所有模型返回的非空签名都保留；
	// 上游 0.2.32 在此处按 claude.PreservesThinkingSignatures 模型条件置位，宽判无条件置 true 是其超集，不吸收）
	state.PreserveThinkingSignatures = true
	if evt.Message != nil {
		state.ResponseID = evt.Message.ID
		if state.Model == "" {
			state.Model = evt.Message.Model
		}
		if evt.Message.Usage.InputTokens > 0 {
			state.InputTokens = evt.Message.Usage.InputTokens
		}
		if evt.Message.Usage.CacheReadInputTokens > 0 {
			state.CacheReadInputTokens = evt.Message.Usage.CacheReadInputTokens
		}
		if details := evt.Message.Usage.OutputTokensDetails; details != nil {
			state.ReasoningTokens = details.ThinkingTokens
		}
		state.mergeCacheCreationUsage(evt.Message.Usage)
	}

	if state.CreatedSent {
		return nil
	}
	state.CreatedSent = true

	// Emit response.created
	return []ResponsesStreamEvent{makeResponsesCreatedEvent(state)}
}

func anthToResHandleContentBlockStart(evt *AnthropicStreamEvent, state *AnthropicEventToResponsesState) []ResponsesStreamEvent {
	if evt.ContentBlock == nil {
		return nil
	}

	var events []ResponsesStreamEvent

	switch evt.ContentBlock.Type {
	case "thinking", "redacted_thinking":
		// 开新 item 前必须先关掉在开的那个，与下面的 tool_use 分支一致。
		// 一个 message item 在它的 text 块 content_block_stop 时是刻意保持打开的
		// （同一 item 里可能还有后续 text 块），所以 thinking 块到来时它仍然开着：
		// 不关就直接被 CurrentItemType/CurrentItemID 覆盖，累积在 CurrentContent
		// 里的助手文本既不会进 state.Outputs，也拿不到 output_item.done，
		// response.completed 于是只带 reasoning——客户端看到的是「成功但无输出」。
		// 交错思考（interleaved-thinking，本仓库在 anthropic-beta 透传里明确支持）
		// 会稳定产生 text → thinking 这个顺序。
		events = append(events, closeCurrentResponsesItem(state)...)

		state.CurrentItemID = generateItemID()
		state.CurrentItemType = "reasoning"
		state.CurrentThinking = *evt.ContentBlock
		state.CurrentSummary = ""
		state.SummaryPartOpen = false
		state.currentSummaryBuffer = nil
		state.currentSignatureBuffer = nil
		state.ContentIndex = 0

		events = append(events, makeResponsesEvent(state, "response.output_item.added", &ResponsesStreamEvent{
			OutputIndex: state.OutputIndex,
			Item: &ResponsesOutput{
				Type: "reasoning",
				ID:   state.CurrentItemID,
			},
		}))
		// Thinking text already on the block start is streamed as the summary's first delta, in its announced part.
		events = append(events, appendReasoningSummary(state, evt.ContentBlock.Thinking)...)

	case "text":
		// FORK-ANCHOR: responses-anthropic-lazy-text-item（二开：文本块起点不再提前发 output_item.added(message)
		// 与 content_part.added，改由首个可见 span（anthToResEmitTextSpan）懒开——整块被判思考改道 reasoning 时
		// 不再留下只含空 output_text 的 message 项，与非流式行为一致）
		// response.content_part.added 仍由 anthToResEmitTextSpan 在首个 delta 前发出，
		// 满足「content_part.added 必须先于 output_text.delta」的排序断言。
		//
		// FORK-ANCHOR: cc-anthropic-bridge-thinking-tag-guard-multi-block（二开：每个 text 块独立判定，重置守卫状态避免后续块首行标签泄露）
		state.textGuard = ccTextGuard{}
		// FORK-ANCHOR: cm-anthropic-responses-citations-delta-url-citation（二开：新 text 块起点重置累计可见文本，
		// citations_delta 的 cited_text 只在本块可见文本内定位）
		state.visibleText = ""
		state.visibleTextBuffer = nil

	case "tool_use":
		// Close previous item if any
		events = append(events, closeCurrentResponsesItem(state)...)

		state.CurrentItemID = generateItemID()
		state.CurrentItemType = "function_call"
		// FORK-ANCHOR: responses-anthropic-empty-tool-use-id-fallback（二开：流式 tool_use 缺 id 时兜底非空唯一 CallID）
		state.CurrentCallID = toResponsesCallID(anthropicToolUseID(evt.ContentBlock.ID))
		state.CurrentName = evt.ContentBlock.Name
		// The canonical Anthropic stream leaves input empty here and streams the
		// arguments as input_json_delta, but Anthropic-compatible relays may put
		// the complete arguments on this event and never send a delta. Keep them
		// as a seed rather than emitting now: a delta, if one follows, is
		// authoritative and must not be concatenated onto this JSON.
		state.PendingToolInput = seedToolArguments(evt.ContentBlock.Input)

		events = append(events, makeResponsesEvent(state, "response.output_item.added", &ResponsesStreamEvent{
			OutputIndex: state.OutputIndex,
			Item: &ResponsesOutput{
				Type:   "function_call",
				ID:     state.CurrentItemID,
				CallID: state.CurrentCallID,
				Name:   state.CurrentName,
				Status: "in_progress",
			},
		}))

	// FORK-ANCHOR: cm-anthropic-responses-server-tool-use-item（二开：server_tool_use 块
	// 映射为 web_search_call 输出项的生命周期事件；仅 legacy web_search 工具名识别，
	// 其它 server 工具（如 code_execution）忽略不映射。）
	// FORK-ANCHOR: cm-anthropic-responses-web-search-result-stream-pairing（二开：不再在块起点
	// 立即发射，先关掉当前项后压入 pendingWebSearchCalls，待 web_search_tool_result 配对后
	// 一次性发完整生命周期，保证 done 事件带 sources。）
	// 空 ID 的回退 index 取 OutputIndex + 压入前的 pending 长度：OutputIndex 只在发射时
	// 递增，pending 期间连续两个空 ID 块会拿到同一个 ws_legacy_index_N，按 pending 计数错开。
	case "server_tool_use":
		if !isLegacyWebSearchToolName(evt.ContentBlock.Name) {
			return nil
		}
		var inputMap map[string]any
		if len(evt.ContentBlock.Input) > 0 {
			_ = json.Unmarshal(evt.ContentBlock.Input, &inputMap)
		}
		events = append(events, closeCurrentResponsesItem(state)...)
		state.pendingWebSearchCalls = append(state.pendingWebSearchCalls, pendingWebSearchCall{
			BlockID: evt.ContentBlock.ID,
			Item: ResponsesOutput{
				Type: "web_search_call",
				ID:   legacyWebSearchCallID(evt.ContentBlock.ID, state.OutputIndex+len(state.pendingWebSearchCalls)),
				Action: &WebSearchAction{
					Type:  "search",
					Query: legacyWebSearchQuery(inputMap),
				},
			},
		})

	// FORK-ANCHOR: cm-anthropic-responses-web-search-result-stream-pairing（二开：
	// web_search_tool_result 与 pending 的 web_search_call 按 tool_use_id 配对，结果列表
	// 压成 sources 后一次性发完整生命周期；ToolUseID 为空或未匹配到取最近一个 pending；
	// 孤儿结果（无 pending）忽略；content 是错误对象时 sources 为空、item 照常发出。）
	case "web_search_tool_result":
		var contentRaw any
		if len(evt.ContentBlock.Content) > 0 {
			_ = json.Unmarshal(evt.ContentBlock.Content, &contentRaw)
		}
		sources := legacyWebSearchSources(contentRaw)
		match := -1
		if evt.ContentBlock.ToolUseID != "" {
			for i := range state.pendingWebSearchCalls {
				if state.pendingWebSearchCalls[i].BlockID == evt.ContentBlock.ToolUseID {
					match = i
					break
				}
			}
		}
		if match < 0 && len(state.pendingWebSearchCalls) > 0 {
			match = len(state.pendingWebSearchCalls) - 1
		}
		if match < 0 {
			return nil
		}
		pending := state.pendingWebSearchCalls[match]
		state.pendingWebSearchCalls = append(state.pendingWebSearchCalls[:match], state.pendingWebSearchCalls[match+1:]...)
		if sources != nil && pending.Item.Action != nil {
			pending.Item.Action.Sources = sources
		}
		return state.EmitWebSearchCall(pending.Item)
	}

	return events
}

func anthToResHandleContentBlockDelta(evt *AnthropicStreamEvent, state *AnthropicEventToResponsesState) []ResponsesStreamEvent {
	if evt.Delta == nil {
		return nil
	}

	switch evt.Delta.Type {
	case "text_delta":
		if evt.Delta.Text == "" {
			return nil
		}
		// FORK-ANCHOR: cc-anthropic-bridge-thinking-tag-guard（二开：文本先过守卫，
		// 标签内容进 reasoning summary，正文仍走 output_text.delta）
		return anthToResEmitTextSpans(state, state.textGuard.feed(evt.Delta.Text))

	case "thinking_delta":
		return appendReasoningSummary(state, evt.Delta.Thinking)

	case "input_json_delta":
		if evt.Delta.PartialJSON == "" {
			return nil
		}
		// FORK-ANCHOR: cm-anthropic-responses-input-json-delta-guard（二开：没有打开的
		// function_call 时 input_json_delta 是 stray 帧（如 server_tool_use 块的参数增量），
		// 清掉 pending 种子直接丢弃，不发 function_call_arguments.delta 污染当前项。）
		if state.CurrentItemType != "function_call" {
			state.PendingToolInput = ""
			return nil
		}
		// A real delta supersedes whatever content_block_start carried; keeping
		// both would splice two complete JSON documents together.
		state.PendingToolInput = ""
		state.CurrentArgs = appendStreamString(&state.currentArgsBuffer, state.CurrentArgs, evt.Delta.PartialJSON)
		return []ResponsesStreamEvent{makeResponsesEvent(state, "response.function_call_arguments.delta", &ResponsesStreamEvent{
			OutputIndex: state.OutputIndex,
			Delta:       evt.Delta.PartialJSON,
			ItemID:      state.CurrentItemID,
			CallID:      state.CurrentCallID,
			Name:        state.CurrentName,
		})}

	case "signature_delta":
		// Keep signatures in the opaque bridge envelope, never in visible text.
		// FORK-ANCHOR: thinking-signature-envelope-wide-gating（二开：不再按模型丢弃签名，空签名 delta 不会改变当前值）
		state.CurrentThinking.Signature = appendStreamString(&state.currentSignatureBuffer, state.CurrentThinking.Signature, evt.Delta.Signature)
		return nil

	// FORK-ANCHOR: cm-anthropic-responses-citations-delta-url-citation（二开：citations_delta
	// 携带 web_search_result_location 引用，在累计可见文本中定位 cited_text 后转成
	// url_citation 注解经 AppendTextAnnotations 发射；char_location 等无 url 类型、
	// 定位不到（含 cited_text 为空）的跳过，不影响文本与工具流。）
	case "citations_delta":
		if len(evt.Delta.Citation) == 0 {
			return nil
		}
		var citation anthropicWebSearchCitation
		if err := json.Unmarshal(evt.Delta.Citation, &citation); err != nil {
			return nil
		}
		annotation, ok := anthropicWebSearchCitationAnnotation(citation, state.visibleText)
		if !ok {
			return nil
		}
		return state.AppendTextAnnotations([]ResponsesAnnotation{annotation})
	}

	return nil
}

// appendReasoningSummary streams thinking text as the reasoning item's summary: the part is announced before its first text.
func appendReasoningSummary(state *AnthropicEventToResponsesState, text string) []ResponsesStreamEvent {
	if text == "" {
		return nil
	}
	var events []ResponsesStreamEvent
	if !state.SummaryPartOpen {
		state.SummaryPartOpen = true
		events = append(events, makeResponsesEvent(state, "response.reasoning_summary_part.added", &ResponsesStreamEvent{
			OutputIndex:  state.OutputIndex,
			SummaryIndex: 0,
			ItemID:       state.CurrentItemID,
			Part:         &ResponsesContentPart{Type: "summary_text", Text: ""},
		}))
	}
	state.CurrentSummary = appendStreamString(&state.currentSummaryBuffer, state.CurrentSummary, text)
	return append(events, makeResponsesEvent(state, "response.reasoning_summary_text.delta", &ResponsesStreamEvent{
		OutputIndex:  state.OutputIndex,
		SummaryIndex: 0,
		Delta:        text,
		ItemID:       state.CurrentItemID,
	}))
}

// anthToResEmitTextSpans maps guard spans onto Responses events: thinking text
// becomes the open reasoning item's summary, visible text stays output_text.
// FORK-ANCHOR: cc-anthropic-bridge-thinking-tag-guard（二开：span → 事件映射）
func anthToResEmitTextSpans(state *AnthropicEventToResponsesState, spans []ccTextSpan) []ResponsesStreamEvent {
	var events []ResponsesStreamEvent
	for _, span := range spans {
		if span.Text == "" {
			continue
		}
		if span.Kind == ccTextSpanThinking {
			events = append(events, anthToResEmitThinkingSpan(state, span.Text)...)
			continue
		}
		events = append(events, anthToResEmitTextSpan(state, span.Text)...)
	}
	return events
}

// anthToResEmitThinkingSpan opens (or reuses) the reasoning item and streams
// text as its summary. The event payload mirrors the native thinking block
// path's appendReasoningSummary output.
// FORK-ANCHOR: cc-anthropic-bridge-thinking-tag-guard（二开：正文标签 → reasoning summary）
func anthToResEmitThinkingSpan(state *AnthropicEventToResponsesState, text string) []ResponsesStreamEvent {
	if text == "" {
		return nil
	}
	var events []ResponsesStreamEvent
	if state.CurrentItemType != "reasoning" {
		// Close the message item the text block opened; flush its part first so
		// content_part.added/done stay balanced.
		events = append(events, anthToResFlushOpenTextPart(state)...)
		events = append(events, closeCurrentResponsesItem(state)...)

		state.CurrentItemID = generateItemID()
		state.CurrentItemType = "reasoning"
		state.CurrentThinking = AnthropicContentBlock{}
		state.CurrentSummary = ""
		state.SummaryPartOpen = false
		state.currentSummaryBuffer = nil
		state.currentSignatureBuffer = nil
		state.ContentIndex = 0

		events = append(events, makeResponsesEvent(state, "response.output_item.added", &ResponsesStreamEvent{
			OutputIndex: state.OutputIndex,
			Item: &ResponsesOutput{
				Type: "reasoning",
				ID:   state.CurrentItemID,
			},
		}))
	}
	return append(events, appendReasoningSummary(state, text)...)
}

// anthToResEmitTextSpan writes visible text, opening a message item and its
// output_text part when needed.
// FORK-ANCHOR: cc-anthropic-bridge-thinking-tag-guard（二开：正文 span → output_text）
func anthToResEmitTextSpan(state *AnthropicEventToResponsesState, text string) []ResponsesStreamEvent {
	if text == "" {
		return nil
	}
	var events []ResponsesStreamEvent
	if state.CurrentItemType != "message" {
		events = append(events, closeCurrentResponsesItem(state)...)

		state.CurrentItemID = generateItemID()
		state.CurrentItemType = "message"
		state.ContentIndex = 0

		events = append(events, makeResponsesEvent(state, "response.output_item.added", &ResponsesStreamEvent{
			OutputIndex: state.OutputIndex,
			Item: &ResponsesOutput{
				Type:   "message",
				ID:     state.CurrentItemID,
				Role:   "assistant",
				Status: "in_progress",
			},
		}))
	}
	if !state.textPartOpen {
		events = append(events, makeResponsesEvent(state, "response.content_part.added", &ResponsesStreamEvent{
			OutputIndex:  state.OutputIndex,
			ContentIndex: state.ContentIndex,
			ItemID:       state.CurrentItemID,
			Part:         &ResponsesContentPart{Type: "output_text", Text: ""},
		}))
		state.TextAccum = ""
		state.textAccumBuffer = nil
		state.CurrentAnnotations = nil
		state.textPartOpen = true
	}

	state.TextAccum = appendStreamString(&state.textAccumBuffer, state.TextAccum, text)
	// FORK-ANCHOR: cm-anthropic-responses-citations-delta-url-citation（二开：累计可见文本供
	// citations_delta 定位 cited_text；守卫改道 reasoning 的 span 不经过本函数，天然不计入）
	state.visibleText = appendStreamString(&state.visibleTextBuffer, state.visibleText, text)
	return append(events, makeResponsesEvent(state, "response.output_text.delta", &ResponsesStreamEvent{
		OutputIndex:  state.OutputIndex,
		ContentIndex: state.ContentIndex,
		Delta:        text,
		ItemID:       state.CurrentItemID,
	}))
}

// anthToResFlushOpenTextPart closes the open output_text part (done events plus
// folding it into the message item) without closing the message item itself.
// FORK-ANCHOR: cc-anthropic-bridge-thinking-tag-guard（二开：切换 reasoning 前结算正文 part）
func anthToResFlushOpenTextPart(state *AnthropicEventToResponsesState) []ResponsesStreamEvent {
	if state.CurrentItemType != "message" || !state.textPartOpen {
		return nil
	}
	text := state.TextAccum
	state.TextAccum = ""
	state.textAccumBuffer = nil
	annotations := state.CurrentAnnotations
	state.CurrentAnnotations = nil
	state.textPartOpen = false
	contentIndex := state.ContentIndex
	part := ResponsesContentPart{
		Type:        "output_text",
		Text:        text,
		Annotations: annotations,
	}
	state.CurrentContent = append(state.CurrentContent, part)
	// 关掉一个 part 就推进 content_index：同一 item 里后续 text 块要拿到自己的
	// content_index，否则 content_part.added 撞在同一下标上，SDK 的累积式 stream
	// helper 会让后一个 part 覆盖前一个，可见文本丢失。
	// 只在这里推进：新 item 的 content_index 由 closeCurrentResponsesItem 归 0。
	state.ContentIndex++
	return []ResponsesStreamEvent{
		makeResponsesEvent(state, "response.output_text.done", &ResponsesStreamEvent{
			OutputIndex:  state.OutputIndex,
			ContentIndex: contentIndex,
			ItemID:       state.CurrentItemID,
			Text:         text,
		}),
		makeResponsesEvent(state, "response.content_part.done", &ResponsesStreamEvent{
			OutputIndex:  state.OutputIndex,
			ContentIndex: contentIndex,
			ItemID:       state.CurrentItemID,
			Part:         &part,
		}),
	}
}

func anthToResHandleContentBlockStop(evt *AnthropicStreamEvent, state *AnthropicEventToResponsesState) []ResponsesStreamEvent {
	switch state.CurrentItemType {
	case "reasoning":
		return closeCurrentResponsesItem(state)

	case "function_call":
		var events []ResponsesStreamEvent
		// No delta ever arrived, so the arguments the upstream put on
		// content_block_start are all there is. Emit them as one delta here so
		// the done event below still repeats exactly what the deltas streamed.
		if state.CurrentArgs == "" && state.PendingToolInput != "" {
			state.CurrentArgs = state.PendingToolInput
			state.currentArgsBuffer = nil
			events = append(events, makeResponsesEvent(state, "response.function_call_arguments.delta", &ResponsesStreamEvent{
				OutputIndex: state.OutputIndex,
				Delta:       state.PendingToolInput,
				ItemID:      state.CurrentItemID,
				CallID:      state.CurrentCallID,
				Name:        state.CurrentName,
			}))
		} else if state.CurrentArgs == "" && state.PendingToolInput == "" {
			// FORK-ANCHOR: cm-stream-zero-arg-tool-arguments（二开：零参数工具调用从未收到任何参数增量时补发 "{}" delta，保证 done/累积与客户端一致）
			state.CurrentArgs = "{}"
			state.currentArgsBuffer = nil
			events = append(events, makeResponsesEvent(state, "response.function_call_arguments.delta", &ResponsesStreamEvent{
				OutputIndex: state.OutputIndex,
				Delta:       "{}",
				ItemID:      state.CurrentItemID,
				CallID:      state.CurrentCallID,
				Name:        state.CurrentName,
			}))
		}
		state.PendingToolInput = ""

		// Emit function_call_arguments.done + output item done.
		// arguments must repeat exactly what the deltas already streamed for this
		// item: clients reconcile the done event against the accumulated
		// function_call_arguments.delta payloads and reject the call as
		// inconsistent_tool_call when the two disagree. Omitting the field left it
		// empty while the deltas carried the whole JSON.
		events = append(events, makeResponsesEvent(state, "response.function_call_arguments.done", &ResponsesStreamEvent{
			OutputIndex: state.OutputIndex,
			ItemID:      state.CurrentItemID,
			CallID:      state.CurrentCallID,
			Name:        state.CurrentName,
			Arguments:   state.CurrentArgs,
		}))
		events = append(events, closeCurrentResponsesItem(state)...)
		return events

	case "message":
		// Text block is done: emit output_text.done then content_part.done (the
		// order OpenAI uses), both carrying the part's full text. The message
		// item itself stays open since more blocks may follow.
		//
		// FORK-ANCHOR: cc-anthropic-bridge-thinking-tag-guard（二开：文本块结束前
		// 释放守卫缓冲；整块被判成思考时当前项已换成 reasoning）
		events := anthToResEmitTextSpans(state, state.textGuard.finish())
		if state.CurrentItemType != "message" {
			if state.CurrentItemType == "reasoning" {
				events = append(events, closeCurrentResponsesItem(state)...)
			}
			return events
		}
		return append(events, anthToResFlushOpenTextPart(state)...)

	default:
		// FORK-ANCHOR: responses-anthropic-lazy-text-item（二开：懒开 message 后，文本块
		// 未产出可见 span 时当前项为空，此处仍需释放守卫缓冲——否则整块空白/思考文本会滞留到后续块）
		events := anthToResEmitTextSpans(state, state.textGuard.finish())
		if state.CurrentItemType == "reasoning" {
			events = append(events, closeCurrentResponsesItem(state)...)
		}
		if state.CurrentItemType == "message" {
			events = append(events, anthToResFlushOpenTextPart(state)...)
		}
		return events
	}
}

func anthToResHandleMessageDelta(evt *AnthropicStreamEvent, state *AnthropicEventToResponsesState) []ResponsesStreamEvent {
	if evt.Usage != nil {
		if evt.Usage.OutputTokens > 0 {
			state.OutputTokens = evt.Usage.OutputTokens
		}
		if evt.Usage.InputTokens > 0 {
			state.InputTokens = evt.Usage.InputTokens
		}
		if evt.Usage.CacheReadInputTokens > 0 {
			state.CacheReadInputTokens = evt.Usage.CacheReadInputTokens
		}
		if details := evt.Usage.OutputTokensDetails; details != nil {
			state.ReasoningTokens = details.ThinkingTokens
		}
		state.mergeCacheCreationUsage(*evt.Usage)
	}
	if evt.Delta != nil && evt.Delta.StopReason != "" {
		state.StopReason = evt.Delta.StopReason
	}

	return nil
}

func anthToResHandleMessageStop(state *AnthropicEventToResponsesState) []ResponsesStreamEvent {
	if state.CompletedSent {
		return nil
	}

	var events []ResponsesStreamEvent
	// FORK-ANCHOR: cc-anthropic-bridge-thinking-tag-guard（二开：流结束先释放守卫缓冲，再关当前项）
	events = append(events, anthToResEmitTextSpans(state, state.textGuard.finish())...)
	events = append(events, anthToResFlushOpenTextPart(state)...)
	// FORK-ANCHOR: cm-anthropic-responses-web-search-result-stream-pairing（二开：关当前项前
	// 冲刷未配对的 web_search_call（无 sources），保证截断流也有完整输出项）
	events = append(events, anthToResFlushPendingWebSearchCalls(state)...)
	events = append(events, closeCurrentResponsesItem(state)...)

	status, incompleteDetails := anthropicResponsesStreamTerminalState(state.StopReason)
	events = append(events, makeResponsesCompletedEvent(state, status, incompleteDetails))
	state.CompletedSent = true
	return events
}

// --- helper functions ---

func anthropicResponsesStreamTerminalState(stopReason string) (string, *ResponsesIncompleteDetails) {
	switch strings.TrimSpace(stopReason) {
	case "max_tokens":
		return "incomplete", &ResponsesIncompleteDetails{Reason: "max_output_tokens"}
	case "refusal":
		return "incomplete", &ResponsesIncompleteDetails{Reason: "content_filter"}
	default:
		return "completed", nil
	}
}

// seedToolArguments normalizes a tool_use content block's inline input into a
// seed for the streaming converter. Empty, absent and no-argument payloads
// return "" so the existing "{}" fallback still applies and no empty delta is
// synthesized.
func seedToolArguments(input json.RawMessage) string {
	trimmed := strings.TrimSpace(string(input))
	switch trimmed {
	case "", "{}", "null":
		return ""
	}
	return trimmed
}

func closeCurrentResponsesItem(state *AnthropicEventToResponsesState) []ResponsesStreamEvent {
	if state.CurrentItemType == "" {
		return nil
	}

	// All closing paths (block stop, next item, message stop, and stream
	// finalization) must finish an announced summary before finishing its item.
	// Signature-only thinking never opened a summary and needs no part events.
	var events []ResponsesStreamEvent
	if state.CurrentItemType == "reasoning" && state.SummaryPartOpen {
		events = append(events,
			makeResponsesEvent(state, "response.reasoning_summary_text.done", &ResponsesStreamEvent{
				OutputIndex:  state.OutputIndex,
				SummaryIndex: 0,
				ItemID:       state.CurrentItemID,
				Text:         state.CurrentSummary,
			}),
			makeResponsesEvent(state, "response.reasoning_summary_part.done", &ResponsesStreamEvent{
				OutputIndex:  state.OutputIndex,
				SummaryIndex: 0,
				ItemID:       state.CurrentItemID,
				Part:         &ResponsesContentPart{Type: "summary_text", Text: state.CurrentSummary},
			}),
		)
	}

	// Assemble the full item: both output_item.done and response.completed must
	// carry its content. Emitting only {type,id,status} makes SDK-side
	// accumulation produce an empty output.
	item := ResponsesOutput{
		Type:   state.CurrentItemType,
		ID:     state.CurrentItemID,
		Status: "completed",
	}
	switch state.CurrentItemType {
	case "message":
		item.Role = "assistant"
		item.Content = state.CurrentContent
	case "function_call":
		item.CallID = state.CurrentCallID
		item.Name = state.CurrentName
		args := state.CurrentArgs
		if args == "" {
			args = "{}"
		}
		item.Arguments = args
	case "reasoning":
		// FORK-ANCHOR: thinking-signature-envelope-wide-gating（二开：任一模型有非空签名/密文就封信封，空签名块不封信封）
		if state.CurrentThinking.Signature != "" || state.CurrentThinking.Data != "" {
			state.CurrentThinking.Thinking = state.CurrentSummary
			item.EncryptedContent = encodeAnthropicThinking(state.CurrentThinking)
		}
		if state.CurrentSummary != "" {
			item.Summary = []ResponsesSummary{{Type: "summary_text", Text: state.CurrentSummary}}
		}
	}
	state.Outputs = append(state.Outputs, item)

	// Reset
	state.CurrentItemType = ""
	state.CurrentItemID = ""
	state.CurrentCallID = ""
	state.CurrentName = ""
	state.CurrentContent = nil
	state.CurrentAnnotations = nil
	state.textPartOpen = false
	state.CurrentArgs = ""
	state.currentArgsBuffer = nil
	state.PendingToolInput = ""
	state.CurrentSummary = ""
	state.currentSummaryBuffer = nil
	state.SummaryPartOpen = false
	state.CurrentThinking = AnthropicContentBlock{}
	state.currentSignatureBuffer = nil
	state.TextAccum = ""
	state.textAccumBuffer = nil
	state.OutputIndex++
	state.ContentIndex = 0

	return append(events, makeResponsesEvent(state, "response.output_item.done", &ResponsesStreamEvent{
		OutputIndex: state.OutputIndex - 1, // Use the index before increment
		Item:        &item,
	}))
}

func makeResponsesCreatedEvent(state *AnthropicEventToResponsesState) ResponsesStreamEvent {
	// FORK-ANCHOR: responses-anthropic-response-id-fallback（二开：缺 message_start 时 response.id 为空，
	// 用 generateResponsesID 生成 resp_ 前缀 id，避免终态与 created 携带空 id）
	if state.ResponseID == "" {
		state.ResponseID = generateResponsesID()
	}
	seq := state.SequenceNumber
	state.SequenceNumber++
	return ResponsesStreamEvent{
		Type:           "response.created",
		SequenceNumber: seq,
		Response: &ResponsesResponse{
			ID:        state.ResponseID,
			Object:    "response",
			CreatedAt: state.Created,
			Model:     state.Model,
			Status:    "in_progress",
			Output:    []ResponsesOutput{},
		},
	}
}

func makeResponsesCompletedEvent(
	state *AnthropicEventToResponsesState,
	status string,
	incompleteDetails *ResponsesIncompleteDetails,
) ResponsesStreamEvent {
	seq := state.SequenceNumber
	state.SequenceNumber++

	// Anthropic's input_tokens excludes cache_read/cache_creation; add them
	// back to match OpenAI Responses semantics where input_tokens is the total.
	totalInputTokens := state.InputTokens + state.CacheReadInputTokens + state.CacheCreationInputTokens
	usage := &ResponsesUsage{
		InputTokens:              totalInputTokens,
		OutputTokens:             state.OutputTokens,
		TotalTokens:              totalInputTokens + state.OutputTokens,
		CacheCreationInputTokens: state.CacheCreationInputTokens,
	}
	if state.CacheReadInputTokens > 0 {
		usage.InputTokensDetails = &ResponsesInputTokensDetails{
			CachedTokens: state.CacheReadInputTokens,
		}
	}
	usage.OutputTokensDetails = responsesReasoningTokensDetails(state.ReasoningTokens, state.OutputTokens)

	eventType := "response.completed"
	if status == "incomplete" {
		eventType = "response.incomplete"
	}

	// Carry the output items accumulated over the stream. The SDK's
	// get_final_response() reads them straight from the terminal event, so an
	// empty list leaves clients with an empty result.
	outputs := state.Outputs
	if outputs == nil {
		outputs = []ResponsesOutput{}
	}

	return ResponsesStreamEvent{
		Type:           eventType,
		SequenceNumber: seq,
		Response: &ResponsesResponse{
			ID:                state.ResponseID,
			Object:            "response",
			CreatedAt:         state.Created,
			Model:             state.Model,
			Status:            status,
			Output:            outputs,
			Usage:             usage,
			IncompleteDetails: incompleteDetails,
		},
	}
}

func makeResponsesEvent(state *AnthropicEventToResponsesState, eventType string, template *ResponsesStreamEvent) ResponsesStreamEvent {
	seq := state.SequenceNumber
	state.SequenceNumber++

	evt := *template
	evt.Type = eventType
	evt.SequenceNumber = seq
	return evt
}

func generateResponsesID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return "resp_" + hex.EncodeToString(b)
}

func generateItemID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return "item_" + hex.EncodeToString(b)
}
