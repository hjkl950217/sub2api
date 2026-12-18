// FORK: C→M 非流式仅有 thinking 等其它块时不再追加空 text 块；完全无块时仍保留单条空 text 占位。

package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestChatCompletionsResponseToAnthropic_ReasoningWithToolCallsOmitsEmptyText(t *testing.T) {
	resp := &ChatCompletionsResponse{
		ID:    "chatcmpl_reason_tool",
		Model: "deepseek-v4-pro",
		Choices: []ChatChoice{{
			Index: 0,
			Message: ChatMessage{
				Role:             "assistant",
				ReasoningContent: "need the weather tool",
				ToolCalls: []ChatToolCall{{
					ID:   "call_weather",
					Type: "function",
					Function: ChatFunctionCall{
						Name:      "get_weather",
						Arguments: `{"city":"SF"}`,
					},
				}},
			},
			FinishReason: "tool_calls",
		}},
	}

	out := ChatCompletionsResponseToAnthropic(resp, "claude-sonnet-4-20250514")
	require.Len(t, out.Content, 2)
	require.Equal(t, "thinking", out.Content[0].Type)
	require.Equal(t, "need the weather tool", out.Content[0].Thinking)
	require.Equal(t, "tool_use", out.Content[1].Type)
	require.Equal(t, "call_weather", out.Content[1].ID)
	for _, block := range out.Content {
		require.NotEqual(t, "text", block.Type, "已有 thinking/tool_use 块时不得追加空 text 块")
	}
}

func TestChatCompletionsResponseToAnthropic_NoContentKeepsEmptyTextPlaceholder(t *testing.T) {
	resp := &ChatCompletionsResponse{
		ID:    "chatcmpl_empty_message",
		Model: "deepseek-v4-pro",
		Choices: []ChatChoice{{
			Index:        0,
			Message:      ChatMessage{Role: "assistant"},
			FinishReason: "stop",
		}},
	}

	out := ChatCompletionsResponseToAnthropic(resp, "claude-sonnet-4-20250514")
	require.Len(t, out.Content, 1)
	require.Equal(t, "text", out.Content[0].Type)
	require.Equal(t, "", out.Content[0].Text)

	raw, err := json.Marshal(out)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"type":"text"`)
}
