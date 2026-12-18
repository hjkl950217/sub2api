// FORK: 响应桥上游缺 tool call id 时生成非空 tool_use id，避免 omitempty 省略 id 字段。

package apicompat

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestChatCompletionsResponseToAnthropic_MissingToolCallIDGetsFallback(t *testing.T) {
	resp := &ChatCompletionsResponse{
		ID:    "chatcmpl_no_id",
		Model: "deepseek-v4-pro",
		Choices: []ChatChoice{{
			Index: 0,
			Message: ChatMessage{
				Role: "assistant",
				ToolCalls: []ChatToolCall{{
					ID:   "",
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
	require.Len(t, out.Content, 1)
	block := out.Content[0]
	require.Equal(t, "tool_use", block.Type)
	require.NotEmpty(t, strings.TrimSpace(block.ID), "空 tool_call id 必须兜底生成非空 tool_use id")
	require.True(t, strings.HasPrefix(block.ID, "item_"), "兜底 id 应与流式路径同源: %q", block.ID)

	raw, err := json.Marshal(out)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"id":"`+block.ID+`"`)
}

func TestChatCompletionsResponseToAnthropic_NonEmptyToolCallIDPreserved(t *testing.T) {
	cases := []struct {
		name   string
		inID   string
		wantID string
	}{
		{name: "plain id", inID: "call_1", wantID: "call_1"},
		{name: "legacy fc prefix", inID: "fc_toolu_abc", wantID: "toolu_abc"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := &ChatCompletionsResponse{
				Choices: []ChatChoice{{
					Message: ChatMessage{
						Role: "assistant",
						ToolCalls: []ChatToolCall{{
							ID:       tc.inID,
							Type:     "function",
							Function: ChatFunctionCall{Name: "get_weather", Arguments: `{}`},
						}},
					},
					FinishReason: "tool_calls",
				}},
			}
			out := ChatCompletionsResponseToAnthropic(resp, "claude-sonnet-4-20250514")
			require.Len(t, out.Content, 1)
			require.Equal(t, tc.wantID, out.Content[0].ID)
		})
	}
}

func TestResponsesToAnthropic_MissingCallIDGetsFallback(t *testing.T) {
	t.Run("function_call", func(t *testing.T) {
		resp := &ResponsesResponse{
			ID:     "resp_no_fc_id",
			Status: "completed",
			Output: []ResponsesOutput{{
				Type:      "function_call",
				Name:      "get_weather",
				Arguments: `{"city":"SF"}`,
				CallID:    "",
			}},
		}
		out := ResponsesToAnthropic(resp, "gpt-5.2")
		require.Len(t, out.Content, 1)
		block := out.Content[0]
		require.Equal(t, "tool_use", block.Type)
		require.NotEmpty(t, strings.TrimSpace(block.ID), "function_call 缺 call_id 时必须兜底生成 tool_use id")
		require.True(t, strings.HasPrefix(block.ID, "item_"))
		raw, err := json.Marshal(out)
		require.NoError(t, err)
		require.Contains(t, string(raw), `"id":"`+block.ID+`"`)
	})

	t.Run("custom_tool_call", func(t *testing.T) {
		resp := &ResponsesResponse{
			ID:                    "resp_no_custom_id",
			Status:                "completed",
			RenderCustomToolCalls: true,
			Output: []ResponsesOutput{{
				Type:   "custom_tool_call",
				Name:   "apply_patch",
				Input:  "*** Begin Patch",
				CallID: "",
			}},
		}
		out := ResponsesToAnthropic(resp, "gpt-5.2")
		require.Len(t, out.Content, 1)
		block := out.Content[0]
		require.Equal(t, "tool_use", block.Type)
		require.NotEmpty(t, strings.TrimSpace(block.ID), "custom_tool_call 缺 call_id 时必须兜底生成 tool_use id")
		raw, err := json.Marshal(out)
		require.NoError(t, err)
		require.Contains(t, string(raw), `"id":"`+block.ID+`"`)
	})

	t.Run("tool_search_call", func(t *testing.T) {
		resp := &ResponsesResponse{
			ID:     "resp_no_search_id",
			Status: "completed",
			Output: []ResponsesOutput{{
				Type:      "tool_search_call",
				Arguments: `{"query":"select:WebFetch"}`,
				CallID:    "",
			}},
		}
		out := ResponsesToAnthropic(resp, "gpt-6-astra")
		require.Len(t, out.Content, 1)
		block := out.Content[0]
		require.Equal(t, "tool_use", block.Type)
		require.NotEmpty(t, strings.TrimSpace(block.ID), "tool_search_call 缺 call_id 时必须兜底生成 tool_use id")
		raw, err := json.Marshal(out)
		require.NoError(t, err)
		require.Contains(t, string(raw), `"id":"`+block.ID+`"`)
	})

	t.Run("non-empty call id preserved", func(t *testing.T) {
		resp := &ResponsesResponse{
			ID:     "resp_fc_id",
			Status: "completed",
			Output: []ResponsesOutput{{
				Type:      "function_call",
				Name:      "get_weather",
				Arguments: `{}`,
				CallID:    "call_keep_me",
			}},
		}
		out := ResponsesToAnthropic(resp, "gpt-5.2")
		require.Len(t, out.Content, 1)
		require.Equal(t, "call_keep_me", out.Content[0].ID)
	})
}

func TestResponsesEventToAnthropic_OutputItemAddedMissingCallIDGetsFallback(t *testing.T) {
	for _, itemType := range []string{"function_call", "custom_tool_call"} {
		t.Run(itemType, func(t *testing.T) {
			events := feedResponsesEvents(
				responsesCreated(),
				&ResponsesStreamEvent{
					Type:        "response.output_item.added",
					OutputIndex: 0,
					Item:        &ResponsesOutput{Type: itemType, Name: "get_weather", CallID: ""},
				},
			)
			var start *AnthropicContentBlock
			for _, evt := range events {
				if evt.Type == "content_block_start" && evt.ContentBlock != nil && evt.ContentBlock.Type == "tool_use" {
					start = evt.ContentBlock
				}
			}
			require.NotNil(t, start, "缺少 tool_use content_block_start")
			require.NotEmpty(t, strings.TrimSpace(start.ID), "output_item.added 缺 call_id 时 tool_use id 必须非空")
			raw, err := json.Marshal(start)
			require.NoError(t, err)
			require.Contains(t, string(raw), `"id":"`+start.ID+`"`)
		})
	}
}
