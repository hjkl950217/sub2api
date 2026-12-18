// FORK: R→C 流式工具调用 slot 归一化用例（二开新增测试文件）。
package apicompat

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// 上游 Chat 流式 tool_calls 的 index 不从 0 开始或带空洞（如 1、3）时，
// 桥内部必须按工具出现顺序分配连续 slot，保证每个调用都收到
// function_call_arguments.done / output_item.done 并进入 response.completed
// 的 output；同一工具跨 chunk 的增量保持同一 output_index。
func TestStream_SparseToolCallIndicesStayContiguous(t *testing.T) {
	state := NewChatCompletionsToResponsesStreamState("some-model")
	events := feedChatChunks(t, state, []string{
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_a","type":"function","function":{"name":"exec_command","arguments":"{\"cmd\":"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":3,"id":"call_b","type":"function","function":{"name":"exec_command","arguments":"{\"cmd\":\"date\"}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"\"ls\"}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	})

	require.NoError(t, state.ValidateToolCallArguments())
	events = append(events, FinalizeChatCompletionsResponsesStream(state)...)

	calls := doneFunctionCalls(events)
	require.Len(t, calls, 2, "稀疏 index 的两个工具调用都必须收尾")
	require.Equal(t, "call_a", calls[0].CallID)
	require.Equal(t, "exec_command", calls[0].Name)
	require.JSONEq(t, `{"cmd":"ls"}`, calls[0].Arguments)
	require.Equal(t, "call_b", calls[1].CallID)
	require.Equal(t, "exec_command", calls[1].Name)
	require.JSONEq(t, `{"cmd":"date"}`, calls[1].Arguments)

	addedIndex := map[string]int{}
	doneIndex := map[string]int{}
	deltaIndex := map[string]int{}
	for _, event := range events {
		switch event.Type {
		case "response.output_item.added", "response.output_item.done":
			if event.Item != nil && event.Item.Type == "function_call" {
				if event.Type == "response.output_item.added" {
					addedIndex[event.Item.CallID] = event.OutputIndex
				} else {
					doneIndex[event.Item.CallID] = event.OutputIndex
				}
			}
		case "response.function_call_arguments.delta":
			if event.CallID != "" && event.Delta != "" {
				if prev, ok := deltaIndex[event.CallID]; ok {
					require.Equal(t, prev, event.OutputIndex, "同一工具跨 chunk 的增量必须保持同一 output_index")
				}
				deltaIndex[event.CallID] = event.OutputIndex
			}
		}
	}
	require.Equal(t, 0, addedIndex["call_a"])
	require.Equal(t, 1, addedIndex["call_b"])
	require.Equal(t, addedIndex["call_a"], deltaIndex["call_a"])
	require.Equal(t, addedIndex["call_b"], deltaIndex["call_b"])
	require.Equal(t, addedIndex["call_a"], doneIndex["call_a"])
	require.Equal(t, addedIndex["call_b"], doneIndex["call_b"])

	var completed *ResponsesStreamEvent
	for i := range events {
		if events[i].Type == "response.completed" {
			completed = &events[i]
		}
	}
	require.NotNil(t, completed)
	require.NotNil(t, completed.Response)
	require.Len(t, completed.Response.Output, 2)
	require.Equal(t, "call_a", completed.Response.Output[0].CallID)
	require.Equal(t, "call_b", completed.Response.Output[1].CallID)
}

// 工具调用前面已有 reasoning / message 项时，Responses output_index 按
// 输出项顺序连续递增（reasoning=0、message=1、工具=2/3），上游稀疏的
// tool_calls[].index（2、5）仍归一到连续内部槽位，所有工具都收尾并进入
// response.completed 的 output，同一工具跨 chunk 的增量保持同一 output_index。
func TestStream_SparseToolCallIndicesAfterReasoningAndMessage(t *testing.T) {
	state := NewChatCompletionsToResponsesStreamState("some-model")
	events := feedChatChunks(t, state, []string{
		`{"choices":[{"index":0,"delta":{"reasoning_content":"thinking"}}]}`,
		`{"choices":[{"index":0,"delta":{"content":"hello"}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":2,"id":"call_a","type":"function","function":{"name":"exec_command","arguments":"{\"cmd\":"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":5,"id":"call_b","type":"function","function":{"name":"exec_command","arguments":"{\"cmd\":\"date\"}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":2,"function":{"arguments":"\"ls\"}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	})

	require.NoError(t, state.ValidateToolCallArguments())
	events = append(events, FinalizeChatCompletionsResponsesStream(state)...)

	calls := doneFunctionCalls(events)
	require.Len(t, calls, 2, "稀疏 index 的两个工具调用都必须收尾")
	require.Equal(t, "call_a", calls[0].CallID)
	require.JSONEq(t, `{"cmd":"ls"}`, calls[0].Arguments)
	require.Equal(t, "call_b", calls[1].CallID)
	require.JSONEq(t, `{"cmd":"date"}`, calls[1].Arguments)

	addedIndex := map[string]int{}
	doneIndex := map[string]int{}
	deltaIndex := map[string]int{}
	for _, event := range events {
		switch event.Type {
		case "response.output_item.added", "response.output_item.done":
			if event.Item != nil && event.Item.Type == "function_call" {
				if event.Type == "response.output_item.added" {
					addedIndex[event.Item.CallID] = event.OutputIndex
				} else {
					doneIndex[event.Item.CallID] = event.OutputIndex
				}
			}
		case "response.function_call_arguments.delta":
			if event.CallID != "" && event.Delta != "" {
				if prev, ok := deltaIndex[event.CallID]; ok {
					require.Equal(t, prev, event.OutputIndex, "同一工具跨 chunk 的增量必须保持同一 output_index")
				}
				deltaIndex[event.CallID] = event.OutputIndex
			}
		}
	}
	require.Equal(t, 2, addedIndex["call_a"])
	require.Equal(t, 3, addedIndex["call_b"])
	require.Equal(t, addedIndex["call_a"], deltaIndex["call_a"])
	require.Equal(t, addedIndex["call_b"], deltaIndex["call_b"])
	require.Equal(t, addedIndex["call_a"], doneIndex["call_a"])
	require.Equal(t, addedIndex["call_b"], doneIndex["call_b"])

	var completed *ResponsesStreamEvent
	for i := range events {
		if events[i].Type == "response.completed" {
			completed = &events[i]
		}
	}
	require.NotNil(t, completed)
	require.NotNil(t, completed.Response)
	require.Len(t, completed.Response.Output, 4)
	require.Equal(t, "reasoning", completed.Response.Output[0].Type)
	require.Equal(t, "message", completed.Response.Output[1].Type)
	require.Equal(t, "call_a", completed.Response.Output[2].CallID)
	require.Equal(t, "call_b", completed.Response.Output[3].CallID)
}

// 非流式响应不依赖 tool_calls[].index 字段，直接按数组顺序产出全部调用。
func TestChatCompletionsResponseToResponses_SparseToolCallIndicesIncluded(t *testing.T) {
	idx1, idx3 := 1, 3
	resp := &ChatCompletionsResponse{
		ID: "chatcmpl-1",
		Choices: []ChatChoice{{
			Index: 0,
			Message: ChatMessage{
				Role: "assistant",
				ToolCalls: []ChatToolCall{
					{Index: &idx1, ID: "call_a", Type: "function", Function: ChatFunctionCall{Name: "exec_command", Arguments: `{"cmd":"ls"}`}},
					{Index: &idx3, ID: "call_b", Type: "function", Function: ChatFunctionCall{Name: "exec_command", Arguments: `{"cmd":"date"}`}},
				},
			},
			FinishReason: "tool_calls",
		}},
	}

	out := ChatCompletionsResponseToResponses(resp, "some-model", nil, nil, false, nil)
	require.Len(t, out.Output, 2)
	require.Equal(t, "function_call", out.Output[0].Type)
	require.Equal(t, "call_a", out.Output[0].CallID)
	require.JSONEq(t, `{"cmd":"ls"}`, out.Output[0].Arguments)
	require.Equal(t, "function_call", out.Output[1].Type)
	require.Equal(t, "call_b", out.Output[1].CallID)
	require.JSONEq(t, `{"cmd":"date"}`, out.Output[1].Arguments)
	require.Equal(t, "completed", out.Status)
}
