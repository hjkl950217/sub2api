package apicompat

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// 首个 tool_call chunk 缺 id、后续 chunk 才带真实 id 时，同一工具的
// output_item.added / function_call_arguments.delta / arguments.done /
// output_item.done 以及 response.completed 里的 call_id 必须一致（取真实 id），
// 不能 added 用占位 id、后续事件改用真实 id。
func TestStream_ToolCallIDArrivesLateStaysConsistent(t *testing.T) {
	state := NewChatCompletionsToResponsesStreamState("some-model")
	events := feedChatChunks(t, state, []string{
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"type":"function","function":{"name":"exec_command","arguments":"{\"cmd\":"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_real","function":{"arguments":"\"ls\"}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	})
	require.NoError(t, state.ValidateToolCallArguments())
	events = append(events, FinalizeChatCompletionsResponsesStream(state)...)

	var addedID, doneID, argsDoneID string
	var deltaIDs, deltaArgs []string
	var completed *ResponsesResponse
	for i := range events {
		e := &events[i]
		switch e.Type {
		case "response.output_item.added":
			if e.Item != nil && e.Item.Type == "function_call" {
				addedID = e.Item.CallID
			}
		case "response.output_item.done":
			if e.Item != nil && e.Item.Type == "function_call" {
				doneID = e.Item.CallID
			}
		case "response.function_call_arguments.delta":
			deltaIDs = append(deltaIDs, e.CallID)
			deltaArgs = append(deltaArgs, e.Delta)
		case "response.function_call_arguments.done":
			argsDoneID = e.CallID
		case "response.completed":
			completed = e.Response
		}
	}
	require.Equal(t, "call_real", addedID, "output_item.added 必须带后续到达的真实 call_id")
	require.Equal(t, "call_real", doneID)
	require.Equal(t, "call_real", argsDoneID)
	require.NotEmpty(t, deltaIDs)
	for _, id := range deltaIDs {
		require.Equal(t, "call_real", id)
	}
	require.JSONEq(t, `{"cmd":"ls"}`, strings.Join(deltaArgs, ""))
	require.NotNil(t, completed)
	require.Len(t, completed.Output, 1)
	require.Equal(t, "call_real", completed.Output[0].CallID)
	require.JSONEq(t, `{"cmd":"ls"}`, completed.Output[0].Arguments)
}

// 上游始终不给 id 时，整条流用同一个非空占位 id，且参数拼接保持完整。
func TestStream_ToolCallWithoutAnyIDUsesOneStablePlaceholder(t *testing.T) {
	state := NewChatCompletionsToResponsesStreamState("some-model")
	events := feedChatChunks(t, state, []string{
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"type":"function","function":{"name":"exec_command","arguments":"{\"cmd\":"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"ls\"}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	})
	require.NoError(t, state.ValidateToolCallArguments())
	events = append(events, FinalizeChatCompletionsResponsesStream(state)...)

	var addedID, doneID, argsDoneID string
	var deltaIDs, deltaArgs []string
	var completed *ResponsesResponse
	for i := range events {
		e := &events[i]
		switch e.Type {
		case "response.output_item.added":
			if e.Item != nil && e.Item.Type == "function_call" {
				addedID = e.Item.CallID
			}
		case "response.output_item.done":
			if e.Item != nil && e.Item.Type == "function_call" {
				doneID = e.Item.CallID
			}
		case "response.function_call_arguments.delta":
			deltaIDs = append(deltaIDs, e.CallID)
			deltaArgs = append(deltaArgs, e.Delta)
		case "response.function_call_arguments.done":
			argsDoneID = e.CallID
		case "response.completed":
			completed = e.Response
		}
	}
	require.NotEmpty(t, addedID)
	require.Equal(t, addedID, doneID)
	require.Equal(t, addedID, argsDoneID)
	for _, id := range deltaIDs {
		require.Equal(t, addedID, id)
	}
	require.JSONEq(t, `{"cmd":"ls"}`, strings.Join(deltaArgs, ""))
	require.NotNil(t, completed)
	require.Len(t, completed.Output, 1)
	require.Equal(t, addedID, completed.Output[0].CallID)
	require.JSONEq(t, `{"cmd":"ls"}`, completed.Output[0].Arguments)
}
