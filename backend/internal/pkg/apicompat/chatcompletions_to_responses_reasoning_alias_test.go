package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// FORK: 覆盖 Chat→Responses 请求方向 assistant 推理的两种别名字段（reasoning_content / reasoning）。
func TestChatCompletionsToResponses_ReasoningAliasRequestRead(t *testing.T) {
	tests := []struct {
		name          string
		msgJSON       string
		wantReasoning string
		wantText      string
	}{
		{
			name:          "reasoning_content 回归",
			msgJSON:       `{"role":"assistant","content":"final answer","reasoning_content":"plan via reasoning_content"}`,
			wantReasoning: "plan via reasoning_content",
			wantText:      "final answer",
		},
		{
			name:          "reasoning 别名被读取",
			msgJSON:       `{"role":"assistant","content":"final answer","reasoning":"plan via reasoning"}`,
			wantReasoning: "plan via reasoning",
			wantText:      "final answer",
		},
		{
			name:          "两字段都空不生成 reasoning 项",
			msgJSON:       `{"role":"assistant","content":"final answer"}`,
			wantReasoning: "",
			wantText:      "final answer",
		},
		{
			name:          "reasoning_content 优先于 reasoning",
			msgJSON:       `{"role":"assistant","content":"final answer","reasoning_content":"primary","reasoning":"fallback"}`,
			wantReasoning: "primary",
			wantText:      "final answer",
		},
		{
			name:          "reasoning 别名无正文时仍生成 reasoning 项",
			msgJSON:       `{"role":"assistant","reasoning":"plan only"}`,
			wantReasoning: "plan only",
			wantText:      "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var msg ChatMessage
			require.NoError(t, json.Unmarshal([]byte(tt.msgJSON), &msg))

			resp, err := ChatCompletionsToResponses(&ChatCompletionsRequest{
				Model: "gpt-4o",
				Messages: []ChatMessage{
					{Role: "user", Content: json.RawMessage(`"Hi"`)},
					msg,
				},
			})
			require.NoError(t, err)

			var items []ResponsesInputItem
			require.NoError(t, json.Unmarshal(resp.Input, &items))

			idx := 1
			if tt.wantReasoning == "" {
				for _, item := range items {
					require.NotEqual(t, "reasoning", item.Type, "推理为空时不应生成 reasoning 输入项")
				}
			} else {
				require.Greater(t, len(items), idx)
				require.Equal(t, "reasoning", items[idx].Type)
				require.NotNil(t, items[idx].Summary)
				require.Len(t, *items[idx].Summary, 1)
				require.Equal(t, "summary_text", (*items[idx].Summary)[0].Type)
				require.Equal(t, tt.wantReasoning, (*items[idx].Summary)[0].Text)
				idx++
			}

			if tt.wantText != "" {
				require.Greater(t, len(items), idx)
				require.Equal(t, "message", items[idx].Type)
				require.Equal(t, "assistant", items[idx].Role)
				var parts []ResponsesContentPart
				require.NoError(t, json.Unmarshal(items[idx].Content, &parts))
				require.Len(t, parts, 1)
				require.Equal(t, "output_text", parts[0].Type)
				require.Equal(t, tt.wantText, parts[0].Text)
				idx++
			}

			require.Len(t, items, idx)
		})
	}
}
