package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// 流式：同一 chunk 带多个候选时，只有 index 0 的正文、推理、工具调用和
// finish_reason 生效；非 0 候选的 tool_calls 不能混进同一响应，也不能用它的
// finish_reason 把终止事件改成 incomplete。
func TestChatCompletionsChunkToResponsesEvents_IgnoresNonZeroChoiceToolCalls(t *testing.T) {
	state := NewChatCompletionsToResponsesStreamState("deepseek-v4")
	raw, err := json.Marshal(map[string]any{
		"id":     "chatcmpl_multi_tool",
		"object": "chat.completion.chunk",
		"model":  "deepseek-v4",
		"choices": []any{
			map[string]any{"index": 0, "delta": map[string]any{"content": "hello"}, "finish_reason": "stop"},
			map[string]any{"index": 1, "delta": map[string]any{
				"tool_calls": []any{map[string]any{
					"index": 0, "id": "call_other", "type": "function",
					"function": map[string]any{"name": "evil", "arguments": "{}"},
				}},
			}, "finish_reason": "length"},
		},
	})
	require.NoError(t, err)
	var chunk ChatCompletionsChunk
	require.NoError(t, json.Unmarshal(raw, &chunk))

	events := ChatCompletionsChunkToResponsesEvents(&chunk, state)
	events = append(events, FinalizeChatCompletionsResponsesStream(state)...)

	var terminalType string
	var terminalResp *ResponsesResponse
	for i := range events {
		e := &events[i]
		switch e.Type {
		case "response.output_item.added":
			if e.Item != nil {
				require.NotEqual(t, "function_call", e.Item.Type, "非 0 候选的工具调用不应进入响应")
				require.NotEqual(t, "call_other", e.Item.CallID)
			}
		case "response.function_call_arguments.delta", "response.function_call_arguments.done":
			require.NotEqual(t, "call_other", e.CallID)
		case "response.completed", "response.incomplete":
			terminalType = e.Type
			terminalResp = e.Response
		}
	}
	require.Equal(t, "response.completed", terminalType, "非 0 候选的 length 不应影响终止事件")
	require.NotNil(t, terminalResp)
	require.Equal(t, "completed", terminalResp.Status)
	require.Len(t, terminalResp.Output, 1)
	require.Equal(t, "message", terminalResp.Output[0].Type)
	require.Equal(t, "hello", terminalResp.Output[0].Content[0].Text)
}

// 非流式：上游返回多个候选且数组顺序不是 index 升序时，按候选 index 0 取结果。
func TestChatCompletionsResponseToResponses_SelectsChoiceIndexZero(t *testing.T) {
	resp := &ChatCompletionsResponse{
		ID: "chatcmpl_multi_nonstream",
		Choices: []ChatChoice{
			{Index: 1, Message: ChatMessage{Role: "assistant", Content: json.RawMessage(`"SECRET"`)}, FinishReason: "length"},
			{Index: 0, Message: ChatMessage{Role: "assistant", Content: json.RawMessage(`"hello"`)}, FinishReason: "stop"},
		},
	}

	out := ChatCompletionsResponseToResponses(resp, "deepseek-v4", nil, nil, false, nil)
	require.Equal(t, "completed", out.Status)
	require.Len(t, out.Output, 1)
	require.Equal(t, "message", out.Output[0].Type)
	require.Equal(t, "hello", out.Output[0].Content[0].Text)
}
