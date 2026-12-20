//go:build unit

package apicompat

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// 上游省略 response.output_item.added、只发标准字段的参数增量/完成事件和
// output_item.done 时，网关要按 output_index 缓冲参数，收到带 name/call_id 的
// 完整工具项后再一次性宣告工具调用头，否则客户端拿到无 name 的工具调用。
func TestResponsesToChatLazyToolRegister(t *testing.T) {
	state := NewResponsesEventToChatState()

	delta := &ResponsesStreamEvent{
		Type:        "response.function_call_arguments.delta",
		OutputIndex: 2,
		ItemID:      "fc_item",
		Delta:       `{"cmd"`,
	}
	chunks := ResponsesEventToChatChunks(delta, state)
	require.Empty(t, chunks, "标准字段参数增量先到时应先缓冲，不产出无 name 工具头")

	done := &ResponsesStreamEvent{
		Type:        "response.function_call_arguments.done",
		OutputIndex: 2,
		ItemID:      "fc_item",
		Arguments:   `{"cmd":"ls"}`,
	}
	chunks = ResponsesEventToChatChunks(done, state)
	require.Empty(t, chunks, "done 仍缺 name/call_id 时不产出工具头")

	itemDone := &ResponsesStreamEvent{
		Type:        "response.output_item.done",
		OutputIndex: 2,
		Item: &ResponsesOutput{
			Type:      "function_call",
			ID:        "fc_item",
			CallID:    "call_1",
			Name:      "Bash",
			Arguments: `{"cmd":"ls"}`,
		},
	}
	chunks = ResponsesEventToChatChunks(itemDone, state)
	require.Len(t, chunks, 1, "完整工具项到达后应一次性补发带 id/name 与已缓冲参数的头")
	head := chunks[0].Choices[0].Delta.ToolCalls
	require.Len(t, head, 1)
	require.Equal(t, "call_1", head[0].ID)
	require.Equal(t, "Bash", head[0].Function.Name)
	require.Equal(t, `{"cmd":"ls"}`, head[0].Function.Arguments)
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
