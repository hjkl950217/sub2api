// FORK: C→R 方向第 2 轮修复回归测试（content_filter 终止映射、非流式空 call_id 占位、迟到 reasoning 不进 completed.output）。
package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestChatCompletionsResponseToResponses_ContentFilterMapsIncomplete(t *testing.T) {
	content, err := json.Marshal("blocked")
	require.NoError(t, err)
	resp := &ChatCompletionsResponse{
		ID: "chatcmpl_cf",
		Choices: []ChatChoice{{
			Index:        0,
			Message:      ChatMessage{Role: "assistant", Content: content},
			FinishReason: "content_filter",
		}},
	}
	out := ChatCompletionsResponseToResponses(resp, "gpt-4o", nil, nil, false, nil)
	require.Equal(t, "incomplete", out.Status)
	require.NotNil(t, out.IncompleteDetails)
	require.Equal(t, "content_filter", out.IncompleteDetails.Reason)
}

func TestChatBridgeTerminalEvent_ContentFilterEmitsIncomplete(t *testing.T) {
	events := collectStreamEvents(t, []string{
		`{"choices":[{"index":0,"delta":{"role":"assistant","content":"partial"}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"content_filter"}]}`,
	})

	terminals := terminalEvents(events)
	require.Len(t, terminals, 1, "exactly one terminal event")
	term := terminals[0]
	require.Equal(t, "response.incomplete", term.Type)
	require.Equal(t, term.Type, events[len(events)-1].Type, "terminal event must be last")
	require.NotNil(t, term.Response)
	require.Equal(t, "incomplete", term.Response.Status)
	require.NotNil(t, term.Response.IncompleteDetails)
	require.Equal(t, "content_filter", term.Response.IncompleteDetails.Reason)
}

// Chat 响应里缺 id 的工具调用不能在 Responses 输出里丢掉必填 call_id；占位 ID
// 互不重复，显式 ID 原样保留。
func TestChatCompletionsResponseToResponses_EmptyToolCallIDsGetDistinctPlaceholders(t *testing.T) {
	flat := flattenNamespaceToolName("ns", "lookup")
	resp := &ChatCompletionsResponse{
		ID: "chatcmpl_1",
		Choices: []ChatChoice{{
			Index: 0,
			Message: ChatMessage{
				Role: "assistant",
				ToolCalls: []ChatToolCall{
					{Type: "function", Function: ChatFunctionCall{Name: "plain", Arguments: `{"x":1}`}},
					{Type: "function", Function: ChatFunctionCall{Name: "patch", Arguments: `{"input":"diff"}`}},
					{Type: "function", Function: ChatFunctionCall{Name: toolSearchProxyName, Arguments: `{"query":"q"}`}},
					{Type: "function", Function: ChatFunctionCall{Name: flat, Arguments: `{}`}},
					{ID: "call_keep", Type: "function", Function: ChatFunctionCall{Name: "keep", Arguments: `{}`}},
				},
			},
			FinishReason: "tool_calls",
		}},
	}
	out := ChatCompletionsResponseToResponses(resp, "gpt-5.4",
		map[string]bool{"patch": true}, nil, true,
		map[string]NamespacedToolName{flat: {Namespace: "ns", Name: "lookup"}})
	require.Len(t, out.Output, 5)
	require.Equal(t, "function_call", out.Output[0].Type)
	require.Equal(t, "custom_tool_call", out.Output[1].Type)
	require.Equal(t, "tool_search_call", out.Output[2].Type)
	require.Equal(t, "function_call", out.Output[3].Type)
	require.Equal(t, "lookup", out.Output[3].Name)
	require.Equal(t, "ns", out.Output[3].Namespace)
	require.Equal(t, "call_keep", out.Output[4].CallID)

	seen := map[string]bool{}
	for i, item := range out.Output {
		require.NotEmptyf(t, item.CallID, "output %d (%s) must carry a non-empty call_id", i, item.Type)
		if i < 4 {
			require.Falsef(t, seen[item.CallID], "placeholder call_id %q reused", item.CallID)
			seen[item.CallID] = true
		}
	}

	raw, err := json.Marshal(out)
	require.NoError(t, err)
	for i, item := range gjson.ParseBytes(raw).Get("output").Array() {
		require.NotEmptyf(t, item.Get("call_id").String(), "serialized output %d missing call_id: %s", i, raw)
	}
	require.Equal(t, "call_keep", gjson.ParseBytes(raw).Get("output.4.call_id").String())
}
