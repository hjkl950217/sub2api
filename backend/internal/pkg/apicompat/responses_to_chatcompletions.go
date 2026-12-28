package apicompat

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// Non-streaming: ResponsesResponse → ChatCompletionsResponse
// ---------------------------------------------------------------------------

// ResponsesToChatCompletions converts a Responses API response into a Chat
// Completions response. Text output items are concatenated into
// choices[0].message.content, refusal parts into choices[0].message.refusal;
// function_call items become tool_calls.
func ResponsesToChatCompletions(resp *ResponsesResponse, model string) *ChatCompletionsResponse {
	return ResponsesToChatCompletionsWithOptions(resp, model, ResponsesToChatCompletionsOptions{})
}

// ResponsesToChatCompletionsOptions carries output choices that depend on the caller.
type ResponsesToChatCompletionsOptions struct {
	// AnthropicReasoningDetails adds the signed Anthropic thinking blocks of the
	// response as reasoning_details. Set it only where the request direction
	// replays them, so other paths keep their previous output.
	AnthropicReasoningDetails bool
}

// ResponsesToChatCompletionsWithOptions is ResponsesToChatCompletions with opts applied.
func ResponsesToChatCompletionsWithOptions(resp *ResponsesResponse, model string, opts ResponsesToChatCompletionsOptions) *ChatCompletionsResponse {
	id := resp.ID
	if id == "" {
		id = generateChatCmplID()
	}

	out := &ChatCompletionsResponse{
		ID:          id,
		Object:      "chat.completion",
		Created:     time.Now().Unix(),
		Model:       model,
		ServiceTier: resp.ServiceTier,
	}

	var contentText string
	var refusalText string
	var reasoningText string
	var reasoningJoiner ReasoningJoiner
	var reasoningDetails []ChatReasoningDetail
	var toolCalls []ChatToolCall
	var annotations []ChatAnnotation
	textRuneOffset := 0

	for index, item := range resp.Output {
		switch item.Type {
		case "message":
			for _, part := range item.Content {
				switch {
				case part.Type == "output_text":
					if len(part.Annotations) > 0 {
						for _, ann := range part.Annotations {
							if chatAnn, ok := responsesAnnotationToChat(ann, textRuneOffset); ok {
								annotations = append(annotations, chatAnn)
							}
						}
					}
					if part.Text != "" {
						contentText += part.Text
						textRuneOffset += len([]rune(part.Text))
					}
				case part.Type == "refusal" && part.Refusal != "":
					refusalText += part.Refusal
				}
			}
		case "function_call":
			toolCalls = append(toolCalls, ChatToolCall{
				ID:   item.CallID,
				Type: "function",
				Function: ChatFunctionCall{
					Name:      item.Name,
					Arguments: item.Arguments,
				},
			})
		case "custom_tool_call":
			if !resp.RenderCustomToolCalls || (resp.XAIServerSideSearch && IsServerSideSearchCall(item.Type, item.CallID)) {
				continue
			}
			toolCalls = append(toolCalls, ChatToolCall{
				ID:   item.CallID,
				Type: "function",
				Function: ChatFunctionCall{
					Name:      item.Name,
					Arguments: item.Input,
				},
			})
		case "reasoning":
			reasoningText += responsesReasoningText(&reasoningJoiner, index, item)
			if opts.AnthropicReasoningDetails {
				if detail, ok := anthropicThinkingReasoningDetail(item.EncryptedContent, len(reasoningDetails)); ok {
					reasoningDetails = append(reasoningDetails, detail)
				}
			}
		case "web_search_call":
			// silently consumed — results already incorporated into text output
		}
	}

	msg := ChatMessage{Role: "assistant", Refusal: refusalText}
	if len(toolCalls) > 0 {
		msg.ToolCalls = toolCalls
	}
	if len(annotations) > 0 {
		msg.Annotations = annotations
	}
	if contentText != "" {
		raw, _ := json.Marshal(contentText)
		msg.Content = raw
	} else {
		// FORK-ANCHOR: responses-to-chat-content-null-when-empty（二开：无可见文本时显式输出 content:null，不再省略 content 键）
		msg.Content = json.RawMessage("null")
	}
	if reasoningText != "" {
		msg.ReasoningContent = reasoningText
	}
	if len(reasoningDetails) > 0 {
		msg.ReasoningDetails, _ = json.Marshal(reasoningDetails)
	}

	finishReason := responsesStatusToChatFinishReason(resp.Status, resp.IncompleteDetails, toolCalls)

	out.Choices = []ChatChoice{{
		Index:        0,
		Message:      msg,
		FinishReason: finishReason,
	}}

	out.Usage = chatUsageFromResponsesUsage(resp.Usage)

	return out
}

const anthropicReasoningDetailFormat = "anthropic-claude-v1"

// anthropicThinkingReasoningDetail exposes a bridged Anthropic thinking block
// as a reasoning_details entry. The block travels as its opaque envelope: the
// signature covers the thinking text, and a client-visible copy of that text can
// be rewritten on its way out, which would invalidate the signature on replay.
func anthropicThinkingReasoningDetail(encrypted string, index int) (ChatReasoningDetail, bool) {
	if !strings.HasPrefix(encrypted, anthropicThinkingEnvelopePrefix) {
		return ChatReasoningDetail{}, false
	}
	if _, err := decodeAnthropicThinking(encrypted); err != nil {
		return ChatReasoningDetail{}, false
	}
	return ChatReasoningDetail{Type: "reasoning.encrypted", Data: encrypted, Format: anthropicReasoningDetailFormat, Index: index}, true
}

func responsesStatusToChatFinishReason(status string, details *ResponsesIncompleteDetails, toolCalls []ChatToolCall) string {
	switch status {
	case "incomplete":
		if details != nil {
			switch details.Reason {
			case "max_output_tokens":
				return "length"
			case "content_filter":
				return "content_filter"
			}
		}
		return "stop"
	case "completed":
		if len(toolCalls) > 0 {
			return "tool_calls"
		}
		return "stop"
	default:
		return "stop"
	}
}

// ---------------------------------------------------------------------------
// Streaming: ResponsesStreamEvent → []ChatCompletionsChunk (stateful converter)
// ---------------------------------------------------------------------------

// ResponsesEventToChatState tracks state for converting a sequence of Responses
// SSE events into Chat Completions SSE chunks.
type ResponsesEventToChatState struct {
	ID                     string
	Model                  string
	Created                int64
	ServiceTier            string // upstream tier observed on response events; echoed on chunks
	SentRole               bool
	SawToolCall            bool
	SawText                bool
	Finalized              bool        // true after finish chunk has been emitted
	NextToolCallIndex      int         // next sequential tool_call index to assign
	OutputIndexToToolIndex map[int]int // Responses output_index → Chat tool_calls index
	OutputIndexToArguments map[int]string
	argumentBuffers        map[int]*strings.Builder
	reasoningJoiner        ReasoningJoiner
	IncludeUsage           bool
	Usage                  *ChatUsage

	// XAIServerSideSearch is set by callers whose upstream is xAI. A
	// custom_tool_call that IsServerSideSearchCall then never becomes a tool
	// call, because xAI runs it itself.
	XAIServerSideSearch bool
	// ServerSideSearchOutputs 记录被识别为 xAI 服务端搜索的 output_index，
	// 后续参数增量即使缺少 call_id 也不再懒注册成客户端工具调用。
	ServerSideSearchOutputs map[int]bool

	// FORK-ANCHOR: responses-to-chat-tool-registration-lifecycle（二开：记录已宣告的工具头元数据，
	// 供 output_item.added/done 幂等复用 tool index 与补齐缺失的 call_id/name）
	toolCallIDs map[int]string
	toolNames   map[int]string

	// FORK-ANCHOR: responses-to-chat-terminal-cancel-failed（二开：终止事件为失败/取消时记录原因，
	// 转换器不得再输出正常 finish，Finalize 不补 finish/[DONE]）
	TerminalError string

	// FORK-ANCHOR: responses-to-chat-arguments-mismatch（二开：done 参数与已累积增量失配时记录权威值与位置）
	ArgumentMismatchOutputIndex int
	ArgumentMismatchCompleted   string
	ArgumentMismatch            bool

	// AnthropicReasoningDetails emits signed Anthropic thinking blocks as
	// reasoning_details; see ResponsesToChatCompletionsOptions.
	AnthropicReasoningDetails bool
	NextReasoningIndex        int // next reasoning_details index to assign
}

// NewResponsesEventToChatState returns an initialised stream state.
func NewResponsesEventToChatState() *ResponsesEventToChatState {
	return &ResponsesEventToChatState{
		ID:                      generateChatCmplID(),
		Created:                 time.Now().Unix(),
		OutputIndexToToolIndex:  make(map[int]int),
		OutputIndexToArguments:  make(map[int]string),
		ServerSideSearchOutputs: make(map[int]bool),
		toolCallIDs:             make(map[int]string),
		toolNames:               make(map[int]string),
	}
}

// ResponsesEventToChatChunks converts a single Responses SSE event into zero
// or more Chat Completions chunks, updating state as it goes.
func ResponsesEventToChatChunks(evt *ResponsesStreamEvent, state *ResponsesEventToChatState) []ChatCompletionsChunk {
	switch evt.Type {
	case "response.created":
		return resToChatHandleCreated(evt, state)
	case "response.output_text.delta":
		return resToChatHandleTextDelta(evt, state)
	case "response.output_text.annotation.added":
		return resToChatHandleTextAnnotationAdded(evt, state)
	case "response.refusal.delta":
		return resToChatHandleRefusalDelta(evt, state)
	case "response.output_item.added":
		if evt.OutputIndex == state.reasoningJoiner.item {
			state.reasoningJoiner.item = -1 // the index now belongs to another item
		}
		return resToChatHandleOutputItemAdded(evt, state)
	case "response.output_item.done":
		// FORK-ANCHOR: responses-to-chat-tool-registration-lifecycle（二开：处理 output_item.done，补齐省略 added 的上游）
		return resToChatHandleOutputItemDone(evt, state)
	case "response.function_call_arguments.delta",
		// custom/freeform 工具（如新版 apply_patch）的输入增量与 function_call 参数增量同形，
		// 均按 OutputIndex 累加到对应工具调用。
		"response.custom_tool_call_input.delta":
		return resToChatHandleFuncArgsDelta(evt, state)
	case "response.function_call_arguments.done", "response.custom_tool_call_input.done":
		return resToChatHandleFuncArgsDone(evt, state)
	case "response.reasoning_summary_text.delta",
		// 原始推理文本增量（真实 Codex 客户端消费的 reasoning_text.delta），
		// 与 reasoning summary 一样映射为 reasoning_content。
		"response.reasoning_text.delta":
		return resToChatHandleReasoningDelta(evt, state)
	case "response.reasoning_summary_text.done":
		return nil
	// response.done 是 Realtime/WS 与项目透传路径使用的终止别名；
	// 普通 Responses HTTP SSE 的公开终止事件仍以 response.completed 为主。
	case "response.completed", "response.done", "response.incomplete", "response.failed":
		return resToChatHandleCompleted(evt, state)
	case "response.cancelled", "response.canceled":
		// FORK-ANCHOR: responses-to-chat-terminal-cancel-failed（二开：取消事件置 TerminalError 与 Finalized，不产出正常 finish）
		state.Finalized = true
		if state.TerminalError == "" {
			state.TerminalError = "Upstream response was cancelled"
		}
		return nil
	default:
		return nil
	}
}

// FinalizeResponsesChatStream emits a final chunk with finish_reason if the
// stream ended without a proper completion event (e.g. upstream disconnect).
// It is idempotent: if a completion event already emitted the finish chunk,
// this returns nil.
func FinalizeResponsesChatStream(state *ResponsesEventToChatState) []ChatCompletionsChunk {
	if state.Finalized {
		return nil
	}
	state.Finalized = true
	// FORK-ANCHOR: responses-to-chat-terminal-cancel-failed（二开：终止异常或参数失配时不补正常 finish）
	if state.TerminalError != "" {
		return nil
	}

	finishReason := "stop"
	if state.SawToolCall {
		finishReason = "tool_calls"
	}

	chunks := []ChatCompletionsChunk{makeChatFinishChunk(state, finishReason)}

	if state.IncludeUsage && state.Usage != nil {
		chunks = append(chunks, ChatCompletionsChunk{
			ID:          state.ID,
			Object:      "chat.completion.chunk",
			Created:     state.Created,
			Model:       state.Model,
			ServiceTier: state.ServiceTier,
			Choices:     []ChatChunkChoice{},
			Usage:       state.Usage,
		})
	}

	return chunks
}

// ChatChunkToSSE formats a ChatCompletionsChunk as an SSE data line.
func ChatChunkToSSE(chunk ChatCompletionsChunk) (string, error) {
	data, err := json.Marshal(chunk)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("data: %s\n\n", data), nil
}

// --- internal handlers ---

func resToChatHandleCreated(evt *ResponsesStreamEvent, state *ResponsesEventToChatState) []ChatCompletionsChunk {
	if evt.Response != nil {
		if evt.Response.ID != "" {
			state.ID = evt.Response.ID
		}
		if state.Model == "" && evt.Response.Model != "" {
			state.Model = evt.Response.Model
		}
		if evt.Response.ServiceTier != "" {
			state.ServiceTier = evt.Response.ServiceTier
		}
	}
	// Emit the role chunk.
	if state.SentRole {
		return nil
	}
	state.SentRole = true

	role := "assistant"
	return []ChatCompletionsChunk{makeChatDeltaChunk(state, ChatDelta{Role: role})}
}

func resToChatHandleTextDelta(evt *ResponsesStreamEvent, state *ResponsesEventToChatState) []ChatCompletionsChunk {
	if evt.Delta == "" {
		return nil
	}
	state.SawText = true
	content := evt.Delta
	return []ChatCompletionsChunk{makeChatDeltaChunk(state, ChatDelta{Content: &content})}
}

func resToChatHandleTextAnnotationAdded(evt *ResponsesStreamEvent, state *ResponsesEventToChatState) []ChatCompletionsChunk {
	if evt == nil || evt.Annotation == nil {
		return nil
	}
	chatAnn, ok := responsesAnnotationToChat(*evt.Annotation, 0)
	if !ok {
		return nil
	}
	return []ChatCompletionsChunk{makeChatDeltaChunk(state, ChatDelta{
		Annotations: []ChatAnnotation{chatAnn},
	})}
}

func responsesAnnotationToChat(ann ResponsesAnnotation, runeOffset int) (ChatAnnotation, bool) {
	if ann.Type != "url_citation" || strings.TrimSpace(ann.URL) == "" {
		return ChatAnnotation{}, false
	}
	startIdx := ann.StartIndex
	endIdx := ann.EndIndex
	if runeOffset > 0 && (startIdx > 0 || endIdx > 0) {
		startIdx += runeOffset
		endIdx += runeOffset
	}
	return ChatAnnotation{
		Type: "url_citation",
		URLCitation: &ChatURLCitation{
			URL:        ann.URL,
			Title:      ann.Title,
			StartIndex: startIdx,
			EndIndex:   endIdx,
		},
	}, true
}

func resToChatHandleRefusalDelta(evt *ResponsesStreamEvent, state *ResponsesEventToChatState) []ChatCompletionsChunk {
	if evt.Delta == "" {
		return nil
	}
	refusal := evt.Delta
	return []ChatCompletionsChunk{makeChatDeltaChunk(state, ChatDelta{Refusal: &refusal})}
}

// FORK-ANCHOR: responses-to-chat-output-item-added-handler（二开：output_item.added 与 done 共用注册逻辑）
func resToChatHandleOutputItemAdded(evt *ResponsesStreamEvent, state *ResponsesEventToChatState) []ChatCompletionsChunk {
	if evt == nil || evt.Item == nil {
		return nil
	}
	// function_call 与 custom_tool_call（custom/freeform 工具）均按工具调用注册，
	// 以便后续 *_input.delta / *_arguments.delta 能映射到正确的工具索引。
	if evt.Item.Type != "function_call" && evt.Item.Type != "custom_tool_call" {
		return nil
	}
	return resToChatRegisterToolItem(evt.OutputIndex, evt.Item, state)
}

// FORK-ANCHOR: responses-to-chat-output-item-done-handler（二开：部分兼容上游省略
// output_item.added、只在 output_item.done 给完整工具项。done 必须幂等：正常
// added→delta→done 流程不重复发头或参数。）
func resToChatHandleOutputItemDone(evt *ResponsesStreamEvent, state *ResponsesEventToChatState) []ChatCompletionsChunk {
	if evt == nil || evt.Item == nil {
		return nil
	}
	if evt.Item.Type == "reasoning" {
		return resToChatHandleReasoningItemDone(evt, state)
	}
	if evt.Item.Type != "function_call" && evt.Item.Type != "custom_tool_call" {
		return nil
	}
	completed := evt.Item.Arguments
	if evt.Item.Type == "custom_tool_call" {
		completed = evt.Item.Input
	}
	if chunks := resToChatRegisterToolItem(evt.OutputIndex, evt.Item, state); len(chunks) > 0 {
		idx, ok := state.OutputIndexToToolIndex[evt.OutputIndex]
		if !ok || completed == "" {
			return chunks
		}
		return resToChatReconcileToolArguments(evt.OutputIndex, idx, completed, state, chunks)
	}
	idx, ok := state.OutputIndexToToolIndex[evt.OutputIndex]
	if !ok || completed == "" {
		return nil
	}
	return resToChatReconcileToolArguments(evt.OutputIndex, idx, completed, state, nil)
}

// FORK-ANCHOR: responses-to-chat-tool-registration-lifecycle（二开：工具注册生命周期统一入口，
// 为新增的 tool 元数据 map 做懒初始化）
func resToChatEnsureToolMaps(state *ResponsesEventToChatState) {
	if state.toolCallIDs == nil {
		state.toolCallIDs = make(map[int]string)
	}
	if state.toolNames == nil {
		state.toolNames = make(map[int]string)
	}
	if state.OutputIndexToToolIndex == nil {
		state.OutputIndexToToolIndex = make(map[int]int)
	}
	if state.OutputIndexToArguments == nil {
		state.OutputIndexToArguments = make(map[int]string)
	}
	if state.ServerSideSearchOutputs == nil {
		state.ServerSideSearchOutputs = make(map[int]bool)
	}
}

// FORK-ANCHOR: responses-to-chat-tool-registration-lifecycle（二开：记录工具头的 call_id/name，
// 供 added/done 复用与补全）
func resToChatSetToolMetadata(state *ResponsesEventToChatState, idx int, callID, name string) {
	resToChatEnsureToolMaps(state)
	state.toolCallIDs[idx] = callID
	state.toolNames[idx] = strings.TrimSpace(name)
}

// FORK-ANCHOR: responses-to-chat-tool-registration-lifecycle（二开：完整工具项注册逻辑）
// resToChatRegisterToolItem 处理完整工具项（output_item.added / output_item.done）。
// 已注册的 output_index 复用已有 tool index、不递增 NextToolCallIndex；仅当之前未发过
// 完整 name/call_id 时发同一 index 的补全头（不带新参数）。未注册且 item.Name 非空时
// 分配 index，并在首个 chunk 里带上已缓冲参数（缓冲为空时回退 item 自身参数/custom input）。
func resToChatRegisterToolItem(outputIndex int, item *ResponsesOutput, state *ResponsesEventToChatState) []ChatCompletionsChunk {
	if state.XAIServerSideSearch && IsServerSideSearchCall(item.Type, item.CallID) {
		if state.ServerSideSearchOutputs == nil {
			state.ServerSideSearchOutputs = make(map[int]bool)
		}
		state.ServerSideSearchOutputs[outputIndex] = true
		return nil
	}
	resToChatEnsureToolMaps(state)
	itemName := strings.TrimSpace(item.Name)
	callID := item.CallID
	if callID == "" {
		callID = item.ID
	}
	if idx, registered := state.OutputIndexToToolIndex[outputIndex]; registered {
		if itemName == "" {
			return nil
		}
		if state.toolNames[idx] != "" && state.toolCallIDs[idx] != "" {
			return nil
		}
		if callID == "" {
			callID = state.toolCallIDs[idx]
		}
		if callID == "" {
			callID = generateItemID()
		}
		state.toolCallIDs[idx] = callID
		state.toolNames[idx] = itemName
		return []ChatCompletionsChunk{makeChatDeltaChunk(state, ChatDelta{
			ToolCalls: []ChatToolCall{{
				Index: &idx,
				ID:    callID,
				Type:  "function",
				Function: ChatFunctionCall{
					Name: itemName,
				},
			}},
		})}
	}
	if itemName == "" {
		return nil
	}
	if callID == "" {
		callID = generateItemID()
	}
	idx := state.NextToolCallIndex
	state.NextToolCallIndex++
	state.OutputIndexToToolIndex[outputIndex] = idx
	state.toolCallIDs[idx] = callID
	state.toolNames[idx] = itemName
	state.SawToolCall = true

	// FORK-ANCHOR: responses-to-chat-output-added-call-id-fallback（二开：CallID 为空时回退 Item.ID，均空生成占位）
	args := state.OutputIndexToArguments[outputIndex]
	if args == "" {
		if item.Type == "custom_tool_call" {
			args = item.Input
		} else {
			args = item.Arguments
		}
		if args != "" {
			state.OutputIndexToArguments[outputIndex] = args
			delete(state.argumentBuffers, outputIndex)
		}
	}
	return []ChatCompletionsChunk{makeChatDeltaChunk(state, ChatDelta{
		ToolCalls: []ChatToolCall{{
			Index: &idx,
			ID:    callID,
			Type:  "function",
			Function: ChatFunctionCall{
				Name:      itemName,
				Arguments: args,
			},
		}},
	})}
}

// resToChatReconcileToolArguments 把 done 事件（或 output_item.done）携带的完整参数与
// 已累积增量对账：相等/空值原样返回；前缀一致补发剩余部分；否则记录失配并置终止错误。
// FORK-ANCHOR: responses-to-chat-arguments-mismatch-reconcile（二开：done 与已累积增量失配时
// 记下 output_index 与权威 completed，不再静默丢弃权威参数）
func resToChatReconcileToolArguments(outputIndex, idx int, completed string, state *ResponsesEventToChatState, events []ChatCompletionsChunk) []ChatCompletionsChunk {
	current := state.OutputIndexToArguments[outputIndex]
	if completed == "" || completed == current {
		return events
	}
	if strings.HasPrefix(completed, current) {
		remainder := completed[len(current):]
		state.OutputIndexToArguments[outputIndex] = completed
		delete(state.argumentBuffers, outputIndex)
		return append(events, makeChatDeltaChunk(state, ChatDelta{
			ToolCalls: []ChatToolCall{{
				Index: &idx,
				Function: ChatFunctionCall{
					Arguments: remainder,
				},
			}},
		}))
	}
	state.ArgumentMismatch = true
	state.ArgumentMismatchOutputIndex = outputIndex
	state.ArgumentMismatchCompleted = completed
	if state.TerminalError == "" {
		state.TerminalError = "Upstream tool call arguments did not match streamed deltas"
	}
	state.OutputIndexToArguments[outputIndex] = completed
	delete(state.argumentBuffers, outputIndex)
	return events
}

// FORK-ANCHOR: responses-to-chat-lazy-tool-register（二开：部分第三方 Responses
// 兼容上游省略 response.output_item.added，并在参数增量/完成事件里带非标准
// call_id/name。仅当事件自带非空 name 时沿用懒注册立即发头；标准字段事件先缓冲，
// 等带完整 item 的 output_item.added/done 再宣告头。）
func resToChatLazyRegisterTool(evt *ResponsesStreamEvent, state *ResponsesEventToChatState) (int, []ChatCompletionsChunk, bool) {
	resToChatEnsureToolMaps(state)
	if idx, ok := state.OutputIndexToToolIndex[evt.OutputIndex]; ok {
		return idx, nil, true
	}
	if state.ServerSideSearchOutputs[evt.OutputIndex] {
		return 0, nil, false
	}
	callID := evt.CallID
	if callID == "" {
		callID = evt.ItemID
	}
	itemType := "function_call"
	if strings.HasPrefix(evt.Type, "response.custom_tool_call_input.") {
		itemType = "custom_tool_call"
	}
	if state.XAIServerSideSearch && IsServerSideSearchCall(itemType, callID) {
		return 0, nil, false
	}
	name := strings.TrimSpace(evt.Name)
	if name == "" {
		return 0, nil, false
	}
	idx := state.NextToolCallIndex
	state.OutputIndexToToolIndex[evt.OutputIndex] = idx
	state.NextToolCallIndex++
	state.SawToolCall = true
	resToChatSetToolMetadata(state, idx, callID, name)
	// FORK-ANCHOR: responses-to-chat-lazy-tool-buffer-prefix（二开：懒注册发头时把先到的标准
	// delta 已缓冲的参数前缀并入头部，避免混合事件序列下前缀被静默吞掉）
	args := state.OutputIndexToArguments[evt.OutputIndex]
	return idx, []ChatCompletionsChunk{makeChatDeltaChunk(state, ChatDelta{
		ToolCalls: []ChatToolCall{{
			Index: &idx,
			ID:    callID,
			Type:  "function",
			Function: ChatFunctionCall{
				Name:      name,
				Arguments: args,
			},
		}},
	})}, true
}

// resToChatHandleReasoningItemDone emits a reasoning item only once it is done,
// because the signature is complete only then.
// FORK-ANCHOR: anthropic-reasoning-details-replay（二开：与上游 reasoning_details 回放共存，
// 由 resToChatHandleOutputItemDone 在 reasoning 类型分派到此函数）
func resToChatHandleReasoningItemDone(evt *ResponsesStreamEvent, state *ResponsesEventToChatState) []ChatCompletionsChunk {
	if !state.AnthropicReasoningDetails || evt.Item == nil || evt.Item.Type != "reasoning" {
		return nil
	}
	detail, ok := anthropicThinkingReasoningDetail(evt.Item.EncryptedContent, state.NextReasoningIndex)
	if !ok {
		return nil
	}
	state.NextReasoningIndex++
	raw, err := json.Marshal([]ChatReasoningDetail{detail})
	if err != nil {
		return nil
	}
	return []ChatCompletionsChunk{makeChatDeltaChunk(state, ChatDelta{ReasoningDetails: raw})}
}

func resToChatHandleFuncArgsDelta(evt *ResponsesStreamEvent, state *ResponsesEventToChatState) []ChatCompletionsChunk {
	if evt.Delta == "" {
		return nil
	}
	idx, registered := state.OutputIndexToToolIndex[evt.OutputIndex]
	if !registered {
		if state.ServerSideSearchOutputs[evt.OutputIndex] {
			return nil
		}
		if strings.TrimSpace(evt.Name) == "" {
			// 标准参数增量不带 name/call_id：先写入累积缓冲，等完整工具项到来再宣告头。
			state.OutputIndexToArguments[evt.OutputIndex] = appendIndexedStreamString(&state.argumentBuffers, evt.OutputIndex, state.OutputIndexToArguments[evt.OutputIndex], evt.Delta)
			return nil
		}
		var events []ChatCompletionsChunk
		var ok bool
		idx, events, ok = resToChatLazyRegisterTool(evt, state)
		if !ok {
			return nil
		}
		state.OutputIndexToArguments[evt.OutputIndex] = appendIndexedStreamString(&state.argumentBuffers, evt.OutputIndex, state.OutputIndexToArguments[evt.OutputIndex], evt.Delta)
		return append(events, makeChatDeltaChunk(state, ChatDelta{
			ToolCalls: []ChatToolCall{{
				Index: &idx,
				Function: ChatFunctionCall{
					Arguments: evt.Delta,
				},
			}},
		}))
	}
	state.OutputIndexToArguments[evt.OutputIndex] = appendIndexedStreamString(&state.argumentBuffers, evt.OutputIndex, state.OutputIndexToArguments[evt.OutputIndex], evt.Delta)
	return []ChatCompletionsChunk{makeChatDeltaChunk(state, ChatDelta{
		ToolCalls: []ChatToolCall{{
			Index: &idx,
			Function: ChatFunctionCall{
				Arguments: evt.Delta,
			},
		}},
	})}
}

func resToChatHandleFuncArgsDone(evt *ResponsesStreamEvent, state *ResponsesEventToChatState) []ChatCompletionsChunk {
	completed := evt.Arguments
	if evt.Type == "response.custom_tool_call_input.done" {
		completed = evt.Input
	}
	idx, registered := state.OutputIndexToToolIndex[evt.OutputIndex]
	if !registered {
		if state.ServerSideSearchOutputs[evt.OutputIndex] {
			return nil
		}
		if strings.TrimSpace(evt.Name) == "" {
			// 未注册且无 name 来源：只记下完整参数，等 output_item.done/added 再宣告。
			if completed != "" {
				state.OutputIndexToArguments[evt.OutputIndex] = completed
				delete(state.argumentBuffers, evt.OutputIndex)
			}
			return nil
		}
		var events []ChatCompletionsChunk
		var ok bool
		idx, events, ok = resToChatLazyRegisterTool(evt, state)
		if !ok {
			return nil
		}
		return resToChatReconcileToolArguments(evt.OutputIndex, idx, completed, state, events)
	}
	return resToChatReconcileToolArguments(evt.OutputIndex, idx, completed, state, nil)
}

func resToChatHandleReasoningDelta(evt *ResponsesStreamEvent, state *ResponsesEventToChatState) []ChatCompletionsChunk {
	if evt.Delta == "" {
		return nil
	}
	reasoning := state.reasoningJoiner.Join(evt.OutputIndex, evt.SummaryIndex, evt.Delta)
	return []ChatCompletionsChunk{makeChatDeltaChunk(state, ChatDelta{ReasoningContent: &reasoning})}
}

func resToChatHandleCompleted(evt *ResponsesStreamEvent, state *ResponsesEventToChatState) []ChatCompletionsChunk {
	state.Finalized = true
	// FORK-ANCHOR: responses-to-chat-completed-terminal-guard（二开：已有失配/失败终止标记时不发正常 finish）
	if state.TerminalError != "" {
		return nil
	}
	// FORK-ANCHOR: responses-to-chat-completed-cancel-failed-guard（二开：response.failed 或 failed/cancelled 状态不再当正常完成）
	if message, failed := responsesToChatTerminalFailure(evt); failed {
		state.TerminalError = message
		return nil
	}
	finishReason := "stop"

	if evt.Usage != nil {
		state.Usage = chatUsageFromResponsesUsage(evt.Usage)
	}
	if evt.Response != nil {
		if evt.Response.Usage != nil {
			state.Usage = chatUsageFromResponsesUsage(evt.Response.Usage)
		}
		if evt.Response.ServiceTier != "" {
			state.ServiceTier = evt.Response.ServiceTier
		}

		switch evt.Response.Status {
		case "incomplete":
			if evt.Response.IncompleteDetails != nil {
				switch evt.Response.IncompleteDetails.Reason {
				case "max_output_tokens":
					finishReason = "length"
				case "content_filter":
					finishReason = "content_filter"
				}
			}
		case "completed":
			if state.SawToolCall {
				finishReason = "tool_calls"
			}
		}
	} else if state.SawToolCall {
		finishReason = "tool_calls"
	}

	var chunks []ChatCompletionsChunk
	chunks = append(chunks, makeChatFinishChunk(state, finishReason))

	if state.IncludeUsage && state.Usage != nil {
		chunks = append(chunks, ChatCompletionsChunk{
			ID:          state.ID,
			Object:      "chat.completion.chunk",
			Created:     state.Created,
			Model:       state.Model,
			ServiceTier: state.ServiceTier,
			Choices:     []ChatChunkChoice{},
			Usage:       state.Usage,
		})
	}

	return chunks
}

// FORK-ANCHOR: responses-to-chat-completed-cancel-failed-guard（二开：识别 response.failed 与 failed/cancelled/canceled 终止状态）
func responsesToChatTerminalFailure(evt *ResponsesStreamEvent) (string, bool) {
	if evt == nil {
		return "", false
	}
	if strings.TrimSpace(evt.Type) == "response.failed" {
		if evt.Response != nil && evt.Response.Error != nil && strings.TrimSpace(evt.Response.Error.Message) != "" {
			return strings.TrimSpace(evt.Response.Error.Message), true
		}
		return "Upstream response failed", true
	}
	if evt.Response != nil {
		switch strings.TrimSpace(evt.Response.Status) {
		case "failed":
			if evt.Response.Error != nil && strings.TrimSpace(evt.Response.Error.Message) != "" {
				return strings.TrimSpace(evt.Response.Error.Message), true
			}
			return "Upstream response failed", true
		case "cancelled", "canceled":
			return "Upstream response was cancelled", true
		}
	}
	return "", false
}

func chatUsageFromResponsesUsage(u *ResponsesUsage) *ChatUsage {
	if u == nil {
		return nil
	}
	usage := &ChatUsage{
		PromptTokens:     u.InputTokens,
		CompletionTokens: u.OutputTokens,
		TotalTokens:      u.InputTokens + u.OutputTokens,
	}
	usage.PromptTokensDetails = promptDetailsFromResponses(u.InputTokensDetails)
	if u.CacheCreationInputTokens > 0 {
		if usage.PromptTokensDetails == nil {
			usage.PromptTokensDetails = &ChatTokenDetails{}
		}
		if usage.PromptTokensDetails.CacheWriteTokens == 0 && usage.PromptTokensDetails.CacheCreationTokens == 0 {
			usage.PromptTokensDetails.CacheCreationTokens = u.CacheCreationInputTokens
		}
	}
	usage.CompletionTokensDetails = completionDetailsFromResponses(u.OutputTokensDetails)
	return usage
}

// promptDetailsFromResponses maps Responses-API input_tokens_details into a
// Chat-Completions prompt_tokens_details. Returns nil when nothing would be
// emitted, so upstreams that do not break down prompt usage stay clean.
func promptDetailsFromResponses(src *ResponsesInputTokensDetails) *ChatTokenDetails {
	if src == nil {
		return nil
	}
	if src.CachedTokens == 0 && src.AudioTokens == 0 && src.CacheCreationTokens == 0 && src.CacheWriteTokens == 0 {
		return nil
	}
	return &ChatTokenDetails{
		CachedTokens:        src.CachedTokens,
		AudioTokens:         src.AudioTokens,
		CacheCreationTokens: src.CacheCreationTokens,
		CacheWriteTokens:    src.CacheWriteTokens,
	}
}

// completionDetailsFromResponses maps Responses-API output_tokens_details
// into a Chat-Completions completion_tokens_details. Mirrors the OpenAI
// official CompletionUsage schema: reasoning_tokens, audio_tokens, and
// the predicted-outputs accepted/rejected counts. Returns nil when nothing
// would be emitted so non-reasoning, non-audio responses stay clean.
func completionDetailsFromResponses(src *ResponsesOutputTokensDetails) *ChatTokenDetails {
	if src == nil {
		return nil
	}
	if src.ReasoningTokens == 0 && src.AudioTokens == 0 &&
		src.AcceptedPredictionTokens == 0 && src.RejectedPredictionTokens == 0 {
		return nil
	}
	return &ChatTokenDetails{
		ReasoningTokens:          src.ReasoningTokens,
		AudioTokens:              src.AudioTokens,
		AcceptedPredictionTokens: src.AcceptedPredictionTokens,
		RejectedPredictionTokens: src.RejectedPredictionTokens,
	}
}

func makeChatDeltaChunk(state *ResponsesEventToChatState, delta ChatDelta) ChatCompletionsChunk {
	return ChatCompletionsChunk{
		ID:          state.ID,
		Object:      "chat.completion.chunk",
		Created:     state.Created,
		Model:       state.Model,
		ServiceTier: state.ServiceTier,
		Choices: []ChatChunkChoice{{
			Index:        0,
			Delta:        delta,
			FinishReason: nil,
		}},
	}
}

func makeChatFinishChunk(state *ResponsesEventToChatState, finishReason string) ChatCompletionsChunk {
	// FORK-ANCHOR: responses-to-chat-finish-chunk-empty-delta（二开：终止块 delta 为空对象 {}，不再带 content:\"\"）
	return ChatCompletionsChunk{
		ID:          state.ID,
		Object:      "chat.completion.chunk",
		Created:     state.Created,
		Model:       state.Model,
		ServiceTier: state.ServiceTier,
		Choices: []ChatChunkChoice{{
			Index:        0,
			Delta:        ChatDelta{},
			FinishReason: &finishReason,
		}},
	}
}

// generateChatCmplID returns a "chatcmpl-" prefixed random hex ID.
func generateChatCmplID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return "chatcmpl-" + hex.EncodeToString(b)
}

// ---------------------------------------------------------------------------
// BufferedResponseAccumulator: accumulates SSE delta events for non-streaming
// paths where the terminal event may have empty output.
// ---------------------------------------------------------------------------

type bufferedFuncCall struct {
	OutputIndex           int
	CallID                string
	Name                  string
	Namespace             string
	EncryptedFunctionArgs json.RawMessage
	EncryptedContent      string
	Args                  strings.Builder
	// ServerSideSearch marks a custom_tool_call the xAI server ran itself; it
	// is rebuilt as that item, never as a client function_call.
	ServerSideSearch bool
}

// BufferedResponseAccumulator collects content from Responses SSE delta events
// so that non-streaming handlers can reconstruct output when the terminal event
// (response.completed / response.done) carries an empty output array.
type BufferedResponseAccumulator struct {
	// tool_search_call items arrive complete on output_item.done.
	toolSearchCalls []ResponsesOutput

	text                 strings.Builder
	refusal              strings.Builder
	reasoning            strings.Builder
	funcCalls            []bufferedFuncCall
	outputIndexToFuncIdx map[int]int

	// XAIServerSideSearch is set by callers whose upstream is xAI. A
	// custom_tool_call that IsServerSideSearchCall is then rebuilt as that item
	// instead of as a client function_call.
	XAIServerSideSearch bool

	// limit bounds the bytes retained for reconstruction. Long responses can
	// stream far more text than any terminal-event fallback needs, and this
	// buffer is per in-flight request. Once the limit is exceeded the partial
	// content is dropped and overflow stays set, so callers fall back to the
	// terminal event (or the raw output items) instead of rebuilding output.
	limit    int
	buffered int
	overflow bool
}

// defaultBufferedResponseOutputLimit caps reconstruction buffers at 4 MiB.
// Outputs larger than this almost always carry their items on the terminal
// event, which callers prefer anyway.
const defaultBufferedResponseOutputLimit = 4 << 20

// NewBufferedResponseAccumulator returns an initialised accumulator.
func NewBufferedResponseAccumulator() *BufferedResponseAccumulator {
	return NewBufferedResponseAccumulatorWithLimit(defaultBufferedResponseOutputLimit)
}

// NewBufferedResponseAccumulatorWithLimit returns an accumulator bounded to
// limit bytes. A non-positive limit disables the bound.
func NewBufferedResponseAccumulatorWithLimit(limit int) *BufferedResponseAccumulator {
	return &BufferedResponseAccumulator{
		outputIndexToFuncIdx: make(map[int]int),
		limit:                limit,
	}
}

// ProcessEvent inspects a single Responses SSE event and accumulates any
// content it carries. Only delta events that contribute to the final output
// are handled; all other event types are silently ignored.
// reserveBytes accounts for content about to be retained. It returns false once
// the buffer would exceed its limit; the accumulated content is dropped at that
// point so the memory is released while the stream is still running.
func (a *BufferedResponseAccumulator) reserveBytes(n int) bool {
	if n <= 0 {
		return true
	}
	if a.overflow {
		return false
	}
	if a.limit > 0 && a.buffered+n > a.limit {
		a.overflow = true
		a.dropBuffered()
		return false
	}
	a.buffered += n
	return true
}

func (a *BufferedResponseAccumulator) dropBuffered() {
	a.text.Reset()
	a.refusal.Reset()
	a.reasoning.Reset()
	a.funcCalls = nil
	clear(a.outputIndexToFuncIdx)
}

func (a *BufferedResponseAccumulator) ProcessEvent(event *ResponsesStreamEvent) {
	switch event.Type {
	case "response.output_text.delta":
		if event.Delta != "" && a.reserveBytes(len(event.Delta)) {
			_, _ = a.text.WriteString(event.Delta)
		}
	case "response.refusal.delta":
		if event.Delta != "" && a.reserveBytes(len(event.Delta)) {
			_, _ = a.refusal.WriteString(event.Delta)
		}
	case "response.output_item.added":
		if event.Item != nil && (event.Item.Type == "function_call" || event.Item.Type == "custom_tool_call") {
			itemSize := len(event.Item.CallID) + len(event.Item.Name) + len(event.Item.Namespace) +
				len(event.Item.EncryptedFunctionArgs) + len(event.Item.EncryptedContent)
			if !a.reserveBytes(itemSize) {
				return
			}
			idx := len(a.funcCalls)
			a.outputIndexToFuncIdx[event.OutputIndex] = idx
			a.funcCalls = append(a.funcCalls, bufferedFuncCall{
				OutputIndex:           event.OutputIndex,
				CallID:                event.Item.CallID,
				Name:                  event.Item.Name,
				Namespace:             event.Item.Namespace,
				EncryptedFunctionArgs: event.Item.EncryptedFunctionArgs,
				EncryptedContent:      event.Item.EncryptedContent,
				ServerSideSearch:      a.XAIServerSideSearch && IsServerSideSearchCall(event.Item.Type, event.Item.CallID),
			})
		}
	case "response.function_call_arguments.delta", "response.custom_tool_call_input.delta":
		if event.Delta != "" {
			if idx, ok := a.outputIndexToFuncIdx[event.OutputIndex]; ok && a.reserveBytes(len(event.Delta)) {
				_, _ = a.funcCalls[idx].Args.WriteString(event.Delta)
			}
		}
	case "response.function_call_arguments.done", "response.custom_tool_call_input.done":
		completed := event.Arguments
		if event.Type == "response.custom_tool_call_input.done" {
			completed = event.Input
		}
		if completed != "" {
			if idx, ok := a.outputIndexToFuncIdx[event.OutputIndex]; ok {
				a.buffered -= a.funcCalls[idx].Args.Len()
				a.funcCalls[idx].Args.Reset()
				if a.reserveBytes(len(completed)) {
					_, _ = a.funcCalls[idx].Args.WriteString(completed)
				}
			}
		}
	case "response.output_item.done":
		if event.Item != nil && event.Item.Type == "tool_search_call" {
			a.toolSearchCalls = append(a.toolSearchCalls, *event.Item)
		}
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		if event.Delta != "" && a.reserveBytes(len(event.Delta)) {
			_, _ = a.reasoning.WriteString(event.Delta)
		}
	}
}

// HasContent reports whether any content has been accumulated. It reports false
// once the buffer overflowed, because the partial content was dropped.
func (a *BufferedResponseAccumulator) HasContent() bool {
	return !a.overflow && (a.text.Len() > 0 || a.refusal.Len() > 0 || len(a.funcCalls) > 0 || len(a.toolSearchCalls) > 0 || a.reasoning.Len() > 0)
}

// BuildOutput constructs a []ResponsesOutput from the accumulated delta
// content. The order matches what ResponsesToChatCompletions expects:
// reasoning → message → function_calls.
func (a *BufferedResponseAccumulator) BuildOutput() []ResponsesOutput {
	if a.overflow {
		return nil
	}
	var out []ResponsesOutput

	if a.reasoning.Len() > 0 {
		out = append(out, ResponsesOutput{
			Type: "reasoning",
			Summary: []ResponsesSummary{{
				Type: "summary_text",
				Text: a.reasoning.String(),
			}},
		})
	}

	if a.text.Len() > 0 || a.refusal.Len() > 0 {
		var content []ResponsesContentPart
		if a.text.Len() > 0 {
			content = append(content, ResponsesContentPart{Type: "output_text", Text: a.text.String()})
		}
		if a.refusal.Len() > 0 {
			content = append(content, ResponsesContentPart{Type: "refusal", Refusal: a.refusal.String()})
		}
		out = append(out, ResponsesOutput{
			Type:    "message",
			Role:    "assistant",
			Content: content,
		})
	}

	for i := range a.funcCalls {
		if a.funcCalls[i].ServerSideSearch {
			out = append(out, ResponsesOutput{
				Type:   "custom_tool_call",
				CallID: a.funcCalls[i].CallID,
				Name:   a.funcCalls[i].Name,
				Input:  a.funcCalls[i].Args.String(),
			})
			continue
		}
		out = append(out, ResponsesOutput{
			Type:                  "function_call",
			CallID:                a.funcCalls[i].CallID,
			Name:                  a.funcCalls[i].Name,
			Namespace:             a.funcCalls[i].Namespace,
			EncryptedFunctionArgs: a.funcCalls[i].EncryptedFunctionArgs,
			EncryptedContent:      a.funcCalls[i].EncryptedContent,
			Arguments:             a.funcCalls[i].Args.String(),
		})
	}
	out = append(out, a.toolSearchCalls...)

	return out
}

// SupplementResponseOutput fills resp.Output from accumulated stream content
// when the terminal event delivered an empty output array. It also fills empty
// function-call arguments from authoritative argument-done events.
func (a *BufferedResponseAccumulator) SupplementResponseOutput(resp *ResponsesResponse) {
	if resp == nil {
		return
	}
	if len(resp.Output) == 0 {
		if a.HasContent() {
			resp.Output = a.BuildOutput()
		}
		return
	}

	// The terminal event can carry a non-empty output array whose message has
	// no usable text. Trusting it as-is silently drops the text that already
	// streamed: the client gets an empty reply while usage still bills the
	// terminal output_tokens. Refill it from the accumulated deltas; non-empty
	// terminal text stays authoritative.
	if a.text.Len() > 0 && !responsesOutputHasText(resp.Output) {
		if !fillResponsesOutputText(resp.Output, a.text.String()) {
			resp.Output = append(resp.Output, ResponsesOutput{
				Type: "message",
				Role: "assistant",
				Content: []ResponsesContentPart{{
					Type: "output_text",
					Text: a.text.String(),
				}},
			})
		}
	}

	for outputIndex := range resp.Output {
		item := &resp.Output[outputIndex]
		if item.Type != "function_call" || item.Arguments != "" {
			continue
		}
		for funcIndex := range a.funcCalls {
			call := &a.funcCalls[funcIndex]
			matchesCallID := item.CallID != "" && item.CallID == call.CallID
			if !matchesCallID && call.OutputIndex != outputIndex {
				continue
			}
			if call.Args.Len() > 0 {
				item.Arguments = call.Args.String()
			}
			break
		}
	}
}

// responsesOutputHasText reports whether the terminal output already carries
// usable message text. Whitespace-only text does not count.
func responsesOutputHasText(output []ResponsesOutput) bool {
	for i := range output {
		if output[i].Type != "message" {
			continue
		}
		for _, part := range output[i].Content {
			if part.Type == "output_text" && strings.TrimSpace(part.Text) != "" {
				return true
			}
		}
	}
	return false
}

// fillResponsesOutputText writes text into the first empty output_text part of
// the first message item, adding an output_text part when that message has
// none. It returns false when the output holds no message item, leaving the
// caller to append one.
func fillResponsesOutputText(output []ResponsesOutput, text string) bool {
	for i := range output {
		if output[i].Type != "message" {
			continue
		}
		for j := range output[i].Content {
			if output[i].Content[j].Type != "output_text" {
				continue
			}
			if strings.TrimSpace(output[i].Content[j].Text) == "" {
				output[i].Content[j].Text = text
				return true
			}
		}
		output[i].Content = append(output[i].Content, ResponsesContentPart{
			Type: "output_text",
			Text: text,
		})
		return true
	}
	return false
}
