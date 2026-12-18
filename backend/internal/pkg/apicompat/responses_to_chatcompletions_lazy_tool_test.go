//go:build unit

package apicompat

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// 上游省略 response.output_item.added、只发参数增量时，网关要按
// output_index 懒注册工具调用，否则客户端拿到的事件全部被丢弃。
func TestResponsesToChatLazyToolRegister(t *testing.T) {
	state := NewResponsesEventToChatState()

	delta := &ResponsesStreamEvent{
		Type:        "response.function_call_arguments.delta",
		OutputIndex: 2,
		ItemID:      "fc_item",
		CallID:      "call_1",
		Name:        "Bash",
		Delta:       `{"cmd"`,
	}
	chunks := ResponsesEventToChatChunks(delta, state)
	require.Len(t, chunks, 2, "首个参数增量应同时补发工具调用头")
	head := chunks[0].Choices[0].Delta.ToolCalls
	require.Len(t, head, 1)
	require.Equal(t, "call_1", head[0].ID)
	require.Equal(t, "Bash", head[0].Function.Name)
	body := chunks[1].Choices[0].Delta.ToolCalls
	require.Len(t, body, 1)
	require.Equal(t, `{"cmd"`, body[0].Function.Arguments)

	done := &ResponsesStreamEvent{
		Type:        "response.function_call_arguments.done",
		OutputIndex: 2,
		Arguments:   `{"cmd":"ls"}`,
	}
	chunks = ResponsesEventToChatChunks(done, state)
	require.Len(t, chunks, 1)
	args := chunks[0].Choices[0].Delta.ToolCalls
	require.Len(t, args, 1)
	require.Equal(t, `:"ls"}`, args[0].Function.Arguments)
}

// 已有 output_item.added 的常规流不受影响：参数增量只发参数，不重复补头。
func TestResponsesToChatToolRegisterAfterItemAdded(t *testing.T) {
	state := NewResponsesEventToChatState()

	added := &ResponsesStreamEvent{
		Type:        "response.output_item.added",
		OutputIndex: 0,
		Item:        &ResponsesOutput{Type: "function_call", ID: "fc_item", CallID: "call_0", Name: "Bash"},
	}
	head := ResponsesEventToChatChunks(added, state)
	require.Len(t, head, 1)
	require.Equal(t, "call_0", head[0].Choices[0].Delta.ToolCalls[0].ID)

	delta := &ResponsesStreamEvent{
		Type:        "response.function_call_arguments.delta",
		OutputIndex: 0,
		Delta:       `{"cmd"`,
	}
	chunks := ResponsesEventToChatChunks(delta, state)
	require.Len(t, chunks, 1, "已注册的 output_index 不应重复补工具调用头")
	require.Equal(t, `{"cmd"`, chunks[0].Choices[0].Delta.ToolCalls[0].Function.Arguments)
}
