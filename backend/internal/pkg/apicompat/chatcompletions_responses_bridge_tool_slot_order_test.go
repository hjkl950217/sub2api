// FORK: R→C 流式工具调用槽位与 output_index 顺序用例（二开新增测试文件）。
package apicompat

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func addedOutputIndices(events []ResponsesStreamEvent) []int {
	var indices []int
	for _, e := range events {
		if e.Type == "response.output_item.added" {
			indices = append(indices, e.OutputIndex)
		}
	}
	return indices
}

func addedItemTypes(events []ResponsesStreamEvent) []string {
	var types []string
	for _, e := range events {
		if e.Type == "response.output_item.added" && e.Item != nil {
			types = append(types, e.Item.Type)
		}
	}
	return types
}

func completedResponse(t *testing.T, events []ResponsesStreamEvent) *ResponsesResponse {
	t.Helper()
	for i := range events {
		if events[i].Type == "response.completed" {
			require.NotNil(t, events[i].Response)
			return events[i].Response
		}
	}
	t.Fatalf("response.completed event missing")
	return nil
}

// 首 chunk 缺 id 时不能预先占用 output_index：正文先打开 message 项之后真实 id
// 才到，工具项的 output_item.added 必须仍按 output_index 递增的顺序发出。
func TestStream_LateToolCallIDDoesNotInvertOutputIndexAfterContent(t *testing.T) {
	state := NewChatCompletionsToResponsesStreamState("some-model")
	events := feedChatChunks(t, state, []string{
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"type":"function","function":{"name":"exec_command","arguments":"{\"cmd\":"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"content":"hello"}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_real","function":{"arguments":"\"ls\"}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	})
	require.NoError(t, state.ValidateToolCallArguments())
	events = append(events, FinalizeChatCompletionsResponsesStream(state)...)

	indices := addedOutputIndices(events)
	require.Equal(t, []int{0, 1}, indices, "output_item.added 的 output_index 必须按发出顺序递增")
	require.Equal(t, []string{"message", "function_call"}, addedItemTypes(events))

	completed := completedResponse(t, events)
	require.Len(t, completed.Output, 2)
	require.Equal(t, "message", completed.Output[0].Type)
	require.Equal(t, "function_call", completed.Output[1].Type)
	require.Equal(t, "call_real", completed.Output[1].CallID)
	require.JSONEq(t, `{"cmd":"ls"}`, completed.Output[1].Arguments)
}

// 推理项先打开、接着缺 id 的工具调用占位、随后正文打开 message 项，真实 id
// 最后才到时，三个项的 output_index 与 added 顺序仍保持一致。
func TestStream_LateToolCallIDDoesNotInvertOutputIndexAfterReasoningAndContent(t *testing.T) {
	state := NewChatCompletionsToResponsesStreamState("some-model")
	events := feedChatChunks(t, state, []string{
		`{"choices":[{"index":0,"delta":{"reasoning_content":"plan"}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"type":"function","function":{"name":"exec_command","arguments":"{\"cmd\":"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"content":"hello"}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_real","function":{"arguments":"\"ls\"}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	})
	require.NoError(t, state.ValidateToolCallArguments())
	events = append(events, FinalizeChatCompletionsResponsesStream(state)...)

	require.Equal(t, []int{0, 1, 2}, addedOutputIndices(events),
		"output_item.added 的 output_index 必须按发出顺序递增")
	require.Equal(t, []string{"reasoning", "message", "function_call"}, addedItemTypes(events))

	completed := completedResponse(t, events)
	require.Len(t, completed.Output, 3)
	require.Equal(t, "reasoning", completed.Output[0].Type)
	require.Equal(t, "message", completed.Output[1].Type)
	require.Equal(t, "function_call", completed.Output[2].Type)
	require.Equal(t, "call_real", completed.Output[2].CallID)
	require.JSONEq(t, `{"cmd":"ls"}`, completed.Output[2].Arguments)
}

// 混用无 index 与带 index 的 tool_call chunk 时，同一工具必须落在同一槽位，
// 不能因为先出现无 index 的槽位未登记 index 就拆成两个调用或串槽。
func TestStream_MixedIndexAndNoIndexToolChunksKeepSameSlot(t *testing.T) {
	t.Run("no_index_then_indexed_without_id", func(t *testing.T) {
		state := NewChatCompletionsToResponsesStreamState("some-model")
		events := feedChatChunks(t, state, []string{
			`{"choices":[{"index":0,"delta":{"tool_calls":[{"id":"call_a","type":"function","function":{"name":"exec_command","arguments":"{\"cmd\":"}}]}}]}`,
			`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"ls\"}"}}]}}]}`,
			`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		})
		require.NoError(t, state.ValidateToolCallArguments())
		events = append(events, FinalizeChatCompletionsResponsesStream(state)...)

		calls := doneFunctionCalls(events)
		require.Len(t, calls, 1)
		require.Equal(t, "call_a", calls[0].CallID)
		require.JSONEq(t, `{"cmd":"ls"}`, calls[0].Arguments)
	})

	t.Run("no_index_then_indexed_with_id", func(t *testing.T) {
		state := NewChatCompletionsToResponsesStreamState("some-model")
		events := feedChatChunks(t, state, []string{
			`{"choices":[{"index":0,"delta":{"tool_calls":[{"id":"call_a","type":"function","function":{"name":"exec_command","arguments":"{\"cmd\":"}}]}}]}`,
			`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","function":{"arguments":"\"ls\"}"}}]}}]}`,
			`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		})
		require.NoError(t, state.ValidateToolCallArguments())
		events = append(events, FinalizeChatCompletionsResponsesStream(state)...)

		calls := doneFunctionCalls(events)
		require.Len(t, calls, 1)
		require.Equal(t, "call_a", calls[0].CallID)
		require.JSONEq(t, `{"cmd":"ls"}`, calls[0].Arguments)
	})

	t.Run("indexed_then_no_index_new_call_then_indexed_continue", func(t *testing.T) {
		state := NewChatCompletionsToResponsesStreamState("some-model")
		events := feedChatChunks(t, state, []string{
			`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"exec_command","arguments":"{\"a\":1}"}}]}}]}`,
			`{"choices":[{"index":0,"delta":{"tool_calls":[{"id":"call_b","type":"function","function":{"name":"exec_command","arguments":"{\"b\":"}}]}}]}`,
			`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_b","function":{"arguments":"2}"}}]}}]}`,
			`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		})
		require.NoError(t, state.ValidateToolCallArguments())
		events = append(events, FinalizeChatCompletionsResponsesStream(state)...)

		calls := doneFunctionCalls(events)
		require.Len(t, calls, 2)
		argsByID := map[string]string{}
		for _, c := range calls {
			argsByID[c.CallID] = c.Arguments
		}
		require.JSONEq(t, `{"a":1}`, argsByID["call_a"])
		require.JSONEq(t, `{"b":2}`, argsByID["call_b"])
	})

	t.Run("no_index_missing_id_then_indexed_with_id", func(t *testing.T) {
		state := NewChatCompletionsToResponsesStreamState("some-model")
		events := feedChatChunks(t, state, []string{
			`{"choices":[{"index":0,"delta":{"tool_calls":[{"type":"function","function":{"name":"exec_command","arguments":"{\"cmd\":"}}]}}]}`,
			`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","function":{"arguments":"\"ls\"}"}}]}}]}`,
			`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		})
		require.NoError(t, state.ValidateToolCallArguments())
		events = append(events, FinalizeChatCompletionsResponsesStream(state)...)

		calls := doneFunctionCalls(events)
		require.Len(t, calls, 1)
		require.Equal(t, "call_a", calls[0].CallID)
		require.JSONEq(t, `{"cmd":"ls"}`, calls[0].Arguments)
	})

	// 无 index 的完整调用先隐式占住 index 0，随后另一调用带 index 0 到达时
	// 必须是两个独立槽位，不能按 index 命中后把两段参数拼成非法 JSON。
	t.Run("no_index_with_id_then_indexed_same_index_other_id", func(t *testing.T) {
		state := NewChatCompletionsToResponsesStreamState("some-model")
		events := feedChatChunks(t, state, []string{
			`{"choices":[{"index":0,"delta":{"tool_calls":[{"id":"call_b","type":"function","function":{"name":"exec_command","arguments":"{\"b\":1}"}}]}}]}`,
			`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"arguments":"{\"a\":1}"}}]}}]}`,
			`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		})
		require.NoError(t, state.ValidateToolCallArguments(),
			"两个不同 id 的工具调用不能合并成同一个槽位")
		events = append(events, FinalizeChatCompletionsResponsesStream(state)...)

		calls := doneFunctionCalls(events)
		require.Len(t, calls, 2)
		argsByID := map[string]string{}
		for _, c := range calls {
			argsByID[c.CallID] = c.Arguments
		}
		require.JSONEq(t, `{"b":1}`, argsByID["call_b"])
		require.JSONEq(t, `{"a":1}`, argsByID["call_a"])
	})

	t.Run("no_index_fragment_matches_earlier_slot_by_id", func(t *testing.T) {
		state := NewChatCompletionsToResponsesStreamState("some-model")
		events := feedChatChunks(t, state, []string{
			`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"exec_command","arguments":"{\"cmd\":"}}]}}]}`,
			`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_b","type":"function","function":{"name":"exec_command","arguments":"{\"cmd\":\"date\"}"}}]}}]}`,
			`{"choices":[{"index":0,"delta":{"tool_calls":[{"id":"call_a","function":{"arguments":"\"ls\"}"}}]}}]}`,
			`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		})
		require.NoError(t, state.ValidateToolCallArguments())
		events = append(events, FinalizeChatCompletionsResponsesStream(state)...)

		calls := doneFunctionCalls(events)
		require.Len(t, calls, 2)
		argsByID := map[string]string{}
		for _, c := range calls {
			argsByID[c.CallID] = c.Arguments
		}
		require.JSONEq(t, `{"cmd":"ls"}`, argsByID["call_a"])
		require.JSONEq(t, `{"cmd":"date"}`, argsByID["call_b"])
	})
}

// 混用时同一工具的增量应始终落在同一 output_index，不出现重复的 added/done。
func TestStream_MixedIndexAndNoIndexToolChunksKeepSingleOutputItem(t *testing.T) {
	state := NewChatCompletionsToResponsesStreamState("some-model")
	events := feedChatChunks(t, state, []string{
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"exec_command","arguments":"{\"cmd\":"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"id":"call_b","type":"function","function":{"name":"exec_command","arguments":"{\"b\":"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_b","function":{"arguments":"2}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"ls\"}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	})
	require.NoError(t, state.ValidateToolCallArguments())
	events = append(events, FinalizeChatCompletionsResponsesStream(state)...)

	addedByID := map[string]int{}
	doneByID := map[string]int{}
	deltaByID := map[string]int{}
	for _, e := range events {
		switch e.Type {
		case "response.output_item.added":
			if e.Item != nil && e.Item.Type == "function_call" {
				addedByID[e.Item.CallID] = e.OutputIndex
			}
		case "response.output_item.done":
			if e.Item != nil && e.Item.Type == "function_call" {
				doneByID[e.Item.CallID] = e.OutputIndex
			}
		case "response.function_call_arguments.delta":
			if e.CallID != "" && e.Delta != "" {
				if prev, ok := deltaByID[e.CallID]; ok {
					require.Equal(t, prev, e.OutputIndex, "同一工具跨 chunk 的增量必须保持同一 output_index")
				}
				deltaByID[e.CallID] = e.OutputIndex
			}
		}
	}
	require.Len(t, addedByID, 2)
	require.Len(t, doneByID, 2)
	require.Equal(t, addedByID, doneByID)
	require.Equal(t, addedByID, deltaByID)

	calls := doneFunctionCalls(events)
	require.Len(t, calls, 2)
	argsByID := map[string]string{}
	for _, c := range calls {
		argsByID[c.CallID] = strings.TrimSpace(c.Arguments)
	}
	require.JSONEq(t, `{"cmd":"ls"}`, argsByID["call_a"])
	require.JSONEq(t, `{"b":2}`, argsByID["call_b"])
}
