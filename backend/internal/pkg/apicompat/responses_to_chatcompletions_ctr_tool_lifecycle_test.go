// FORK: C→R 方向第 2 轮修复回归测试（Responses 流式工具注册生命周期：标准字段缓冲、added 去重/补全、done 参数失配终止）。
package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func ctrResToChatStream(events []*ResponsesStreamEvent, state *ResponsesEventToChatState) []ChatCompletionsChunk {
	var out []ChatCompletionsChunk
	for _, evt := range events {
		out = append(out, ResponsesEventToChatChunks(evt, state)...)
	}
	return out
}

func ctrToolCallChunks(chunks []ChatCompletionsChunk) []ChatCompletionsChunk {
	var out []ChatCompletionsChunk
	for _, chunk := range chunks {
		for _, choice := range chunk.Choices {
			if len(choice.Delta.ToolCalls) > 0 {
				out = append(out, chunk)
				break
			}
		}
	}
	return out
}

// 标准字段的事件里，arguments.delta / done 不带 call_id/name：收到完整 item 之前
// 只能缓冲，首个 tool_calls chunk 必须同时带 id、type、name 与已缓冲参数。
func TestResponsesToChatStandardDeltaDoneThenItemDoneEmitsSingleCompleteHeader(t *testing.T) {
	state := NewResponsesEventToChatState()
	state.Model = "gpt-5-codex"
	events := []*ResponsesStreamEvent{
		{Type: "response.function_call_arguments.delta", OutputIndex: 2, Delta: `{"cmd"`},
		{Type: "response.function_call_arguments.done", OutputIndex: 2, Arguments: `{"cmd":"ls"}`},
		{Type: "response.output_item.done", OutputIndex: 2, Item: &ResponsesOutput{Type: "function_call", ID: "fc_2", CallID: "call_2", Name: "Bash", Arguments: `{"cmd":"ls"}`}},
	}
	chunks := ctrResToChatStream(events, state)
	toolChunks := ctrToolCallChunks(chunks)
	require.Len(t, toolChunks, 1, "首个含 tool_calls 的 chunk 应同时带完整头与已缓冲参数")
	tc := toolChunks[0].Choices[0].Delta.ToolCalls[0]
	require.NotNil(t, tc.Index)
	require.Equal(t, 0, *tc.Index)
	require.Equal(t, "call_2", tc.ID)
	require.Equal(t, "function", tc.Type)
	require.Equal(t, "Bash", tc.Function.Name)
	require.Equal(t, `{"cmd":"ls"}`, tc.Function.Arguments)
	require.Equal(t, 0, state.OutputIndexToToolIndex[2])
	require.Equal(t, 1, state.NextToolCallIndex)
	require.True(t, state.SawToolCall)

	raw, err := json.Marshal(toolChunks[0])
	require.NoError(t, err)
	require.Contains(t, string(raw), `"type":"function"`)
	require.Contains(t, string(raw), `"name":"Bash"`)
	require.Contains(t, string(raw), `"arguments":"{\"cmd\":\"ls\"}"`)
}

// arguments.delta 先到、output_item.added 后到：全程只有一个 tool index，
// 后续 delta 沿用该 index，重复 added 不重复分配也不重发头。
func TestResponsesToChatArgumentsDeltaBeforeItemAddedReusesSingleToolIndex(t *testing.T) {
	state := NewResponsesEventToChatState()
	state.Model = "gpt-5-codex"

	delta1 := ResponsesEventToChatChunks(&ResponsesStreamEvent{Type: "response.function_call_arguments.delta", OutputIndex: 2, Delta: `{"cmd"`}, state)
	require.Empty(t, delta1, "参数增量先到时应先缓冲，不产出无 name 工具头")
	require.False(t, state.SawToolCall)

	added := ResponsesEventToChatChunks(&ResponsesStreamEvent{Type: "response.output_item.added", OutputIndex: 2, Item: &ResponsesOutput{Type: "function_call", ID: "fc_2", CallID: "call_2", Name: "Bash"}}, state)
	addToolChunks := ctrToolCallChunks(added)
	require.Len(t, addToolChunks, 1)
	tc := addToolChunks[0].Choices[0].Delta.ToolCalls[0]
	require.NotNil(t, tc.Index)
	require.Equal(t, 0, *tc.Index)
	require.Equal(t, "call_2", tc.ID)
	require.Equal(t, "Bash", tc.Function.Name)
	require.Equal(t, `{"cmd"`, tc.Function.Arguments)
	// added 分配 tool index 0 后 NextToolCallIndex 必须自增到 1；后续重复 added 不得再分配。
	require.Equal(t, 1, state.NextToolCallIndex)

	duplicate := ResponsesEventToChatChunks(&ResponsesStreamEvent{Type: "response.output_item.added", OutputIndex: 2, Item: &ResponsesOutput{Type: "function_call", ID: "fc_2", CallID: "call_2", Name: "Bash"}}, state)
	require.Empty(t, duplicate, "已注册的 output_index 再收到 added 不得重复分配索引或重发头")
	require.Equal(t, 1, state.NextToolCallIndex)

	delta2 := ResponsesEventToChatChunks(&ResponsesStreamEvent{Type: "response.function_call_arguments.delta", OutputIndex: 2, Delta: `:"ls"}`}, state)
	require.Len(t, delta2, 1)
	tc = delta2[0].Choices[0].Delta.ToolCalls[0]
	require.NotNil(t, tc.Index)
	require.Equal(t, 0, *tc.Index)
	require.Empty(t, tc.Function.Name)
	require.Equal(t, `:"ls"}`, tc.Function.Arguments)

	done := ResponsesEventToChatChunks(&ResponsesStreamEvent{Type: "response.function_call_arguments.done", OutputIndex: 2, Arguments: `{"cmd":"ls"}`}, state)
	require.Empty(t, done, "done 与已累积参数一致时不重复补发")
	itemDone := ResponsesEventToChatChunks(&ResponsesStreamEvent{Type: "response.output_item.done", OutputIndex: 2, Item: &ResponsesOutput{Type: "function_call", ID: "fc_2", CallID: "call_2", Name: "Bash", Arguments: `{"cmd":"ls"}`}}, state)
	require.Empty(t, itemDone, "output_item.done 必须幂等")
}

// 流结束仍无任何 name 来源时不得产出无 name 工具调用，finish_reason 也不能是 tool_calls。
func TestResponsesToChatToolWithoutAnyNameSourceProducesNoToolCalls(t *testing.T) {
	state := NewResponsesEventToChatState()
	state.Model = "gpt-5-codex"
	chunks := ctrResToChatStream([]*ResponsesStreamEvent{
		{Type: "response.function_call_arguments.delta", OutputIndex: 1, Delta: `{"cmd"`},
		{Type: "response.function_call_arguments.done", OutputIndex: 1, Arguments: `{"cmd":"ls"}`},
		{Type: "response.output_item.done", OutputIndex: 1, Item: &ResponsesOutput{Type: "function_call", ID: "fc_1", CallID: "call_1"}},
	}, state)
	require.Empty(t, ctrToolCallChunks(chunks), "全程无 name 来源时不得产出无 name 的工具调用头")
	require.False(t, state.SawToolCall)
	all := append(chunks, FinalizeResponsesChatStream(state)...)
	require.Equal(t, "stop", chatFinishReason(all))
}

// 正常 added→delta→done 序列输出与既有断言一致，output_item.done 不重复发头或参数。
func TestResponsesToChatNormalAddedDeltaDoneUnchanged(t *testing.T) {
	state := NewResponsesEventToChatState()
	state.Model = "gpt-5-codex"
	added := ResponsesEventToChatChunks(&ResponsesStreamEvent{Type: "response.output_item.added", OutputIndex: 1, Item: &ResponsesOutput{Type: "function_call", CallID: "call_1", Name: "get_weather"}}, state)
	require.Len(t, added, 1)
	head := added[0].Choices[0].Delta.ToolCalls[0]
	require.Equal(t, "call_1", head.ID)
	require.Equal(t, "get_weather", head.Function.Name)
	require.Equal(t, "", head.Function.Arguments)

	delta := ResponsesEventToChatChunks(&ResponsesStreamEvent{Type: "response.function_call_arguments.delta", OutputIndex: 1, Delta: `{"city":`}, state)
	require.Len(t, delta, 1)
	require.Equal(t, `{"city":`, delta[0].Choices[0].Delta.ToolCalls[0].Function.Arguments)

	done := ResponsesEventToChatChunks(&ResponsesStreamEvent{Type: "response.function_call_arguments.done", OutputIndex: 1, Arguments: `{"city":"Tokyo"}`}, state)
	require.Len(t, done, 1)
	require.Equal(t, `"Tokyo"}`, done[0].Choices[0].Delta.ToolCalls[0].Function.Arguments)

	itemDone := ResponsesEventToChatChunks(&ResponsesStreamEvent{Type: "response.output_item.done", OutputIndex: 1, Item: &ResponsesOutput{Type: "function_call", ID: "fc_1", CallID: "call_1", Name: "get_weather", Arguments: `{"city":"Tokyo"}`}}, state)
	require.Empty(t, itemDone, "正常流程 output_item.done 不得重复发头或参数")
}

// done 与已累积增量不一致时要标记失配并终止，不得静默丢弃权威参数后仍发正常 finish。
func TestResponsesToChatArgumentsDoneMismatchMarksTerminalErrorWithoutNormalFinish(t *testing.T) {
	state := NewResponsesEventToChatState()
	state.Model = "gpt-5-codex"
	ResponsesEventToChatChunks(&ResponsesStreamEvent{Type: "response.output_item.added", OutputIndex: 0, Item: &ResponsesOutput{Type: "function_call", CallID: "call_1", Name: "exec"}}, state)
	ResponsesEventToChatChunks(&ResponsesStreamEvent{Type: "response.function_call_arguments.delta", OutputIndex: 0, Delta: `{"a":`}, state)
	chunks := ResponsesEventToChatChunks(&ResponsesStreamEvent{Type: "response.function_call_arguments.done", OutputIndex: 0, Arguments: `{"b":2}`}, state)
	require.Empty(t, chunks, "失配时不再发错误参数补丁")
	require.True(t, state.ArgumentMismatch)
	require.Equal(t, 0, state.ArgumentMismatchOutputIndex)
	require.Equal(t, `{"b":2}`, state.ArgumentMismatchCompleted)
	require.Equal(t, `{"b":2}`, state.OutputIndexToArguments[0])
	require.NotEmpty(t, state.TerminalError)

	require.Empty(t, ResponsesEventToChatChunks(&ResponsesStreamEvent{Type: "response.completed", Response: &ResponsesResponse{Status: "completed"}}, state))
	require.Empty(t, FinalizeResponsesChatStream(state))
}

// 非标准带 name 但缺 call_id 的事件先懒注册，同 output_index 再收到 output_item.added：
// 必须复用同一 tool index 并只补发一次带 call_id 的补全头（不带新参数），不分配新 index。
func TestResponsesToChatLazyRegisterThenItemAddedCompletesHeader(t *testing.T) {
	state := NewResponsesEventToChatState()
	state.Model = "gpt-5-codex"
	delta := ResponsesEventToChatChunks(&ResponsesStreamEvent{Type: "response.function_call_arguments.delta", OutputIndex: 3, Name: "Bash", Delta: `{"cmd"`}, state)
	toolChunks := ctrToolCallChunks(delta)
	require.Len(t, toolChunks, 2, "懒注册发头 + 参数增量两帧")
	head := toolChunks[0].Choices[0].Delta.ToolCalls[0]
	require.NotNil(t, head.Index)
	require.Equal(t, 0, *head.Index)
	require.Equal(t, "Bash", head.Function.Name)
	require.Equal(t, "", head.ID, "无 call_id 来源时头不带 id")
	require.Equal(t, 1, state.NextToolCallIndex)

	added := ResponsesEventToChatChunks(&ResponsesStreamEvent{Type: "response.output_item.added", OutputIndex: 3, Item: &ResponsesOutput{Type: "function_call", ID: "fc_3", CallID: "call_3", Name: "Bash"}}, state)
	compChunks := ctrToolCallChunks(added)
	require.Len(t, compChunks, 1)
	comp := compChunks[0].Choices[0].Delta.ToolCalls[0]
	require.NotNil(t, comp.Index)
	require.Equal(t, 0, *comp.Index, "补全头必须复用同一 tool index")
	require.Equal(t, "call_3", comp.ID)
	require.Equal(t, "Bash", comp.Function.Name)
	require.Equal(t, "", comp.Function.Arguments, "补全头不带新参数")
	require.Equal(t, 1, state.NextToolCallIndex)

	again := ResponsesEventToChatChunks(&ResponsesStreamEvent{Type: "response.output_item.added", OutputIndex: 3, Item: &ResponsesOutput{Type: "function_call", ID: "fc_3", CallID: "call_3", Name: "Bash"}}, state)
	require.Empty(t, again, "头已完整时再次 added 不得补全或分配")
	require.Equal(t, 1, state.NextToolCallIndex)
}

// 混合事件序列：标准无 name 的 delta 先缓冲前缀，随后同 output_index 的非标准带 name
// 的 delta 触发懒注册，客户端收到的头+增量+done 累积必须等于 done 的权威完整参数，
// 已缓冲前缀不得被吞掉。
func TestResponsesToChatHybridEventsPreserveBufferedPrefix(t *testing.T) {
	state := NewResponsesEventToChatState()
	state.Model = "gpt-5-codex"
	chunks := ctrResToChatStream([]*ResponsesStreamEvent{
		{Type: "response.function_call_arguments.delta", OutputIndex: 2, Delta: `{"cmd":`},
		{Type: "response.function_call_arguments.delta", OutputIndex: 2, CallID: "call_2", Name: "Bash", Delta: `"ls"}`},
		{Type: "response.function_call_arguments.done", OutputIndex: 2, Arguments: `{"cmd":"ls"}`},
	}, state)
	toolChunks := ctrToolCallChunks(chunks)
	require.NotEmpty(t, toolChunks)
	accumulated := ""
	var seenIndexes []int
	for _, chunk := range toolChunks {
		for _, tc := range chunk.Choices[0].Delta.ToolCalls {
			require.NotNil(t, tc.Index)
			seenIndexes = append(seenIndexes, *tc.Index)
			accumulated += tc.Function.Arguments
		}
	}
	require.Equal(t, []int{0, 0}, seenIndexes, "全程只应有一个 tool index")
	require.Equal(t, `{"cmd":"ls"}`, accumulated, "客户端累积参数必须等于 done 的权威完整参数")
	require.False(t, state.ArgumentMismatch)
}
