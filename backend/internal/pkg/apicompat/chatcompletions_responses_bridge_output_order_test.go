package apicompat

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// 文本晚于工具调用到达时：流事件里工具在 output_index 0、message 在 1，
// response.completed.output 的数组位置也必须按 output_index 排列（工具在前、
// 消息在后），不能固定按 reasoning→message→tools 排序。
func TestStream_LateContentAfterToolCallKeepsOutputIndexOrder(t *testing.T) {
	events := collectStreamEvents(t, []string{
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"exec_command","arguments":"{}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"content":"late answer"}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
	})

	addedIndex := map[string]int{}
	var completed *ResponsesResponse
	for i := range events {
		e := &events[i]
		switch e.Type {
		case "response.output_item.added":
			if e.Item != nil {
				addedIndex[e.Item.Type] = e.OutputIndex
			}
		case "response.completed":
			completed = e.Response
		}
	}
	require.Equal(t, 0, addedIndex["function_call"])
	require.Equal(t, 1, addedIndex["message"])

	require.NotNil(t, completed)
	require.Len(t, completed.Output, 2)
	require.Equal(t, "function_call", completed.Output[0].Type)
	require.Equal(t, "call_a", completed.Output[0].CallID)
	require.Equal(t, "message", completed.Output[1].Type)
	require.Equal(t, "late answer", completed.Output[1].Content[0].Text)
}
