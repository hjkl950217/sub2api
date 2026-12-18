//go:build unit

package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// 只有 thinking 的 assistant 轮次没有可回传的 content/tool_calls，序列化成
// {"role":"assistant"} 会被严格上游 400 拒绝；这类轮次应直接跳过。
func TestAnthropicAssistantEmptyDrop_ThinkingOnlyTurnSkipped(t *testing.T) {
	req := &AnthropicRequest{
		Model:     "deepseek-v4-flash",
		MaxTokens: 256,
		Messages: []AnthropicMessage{
			{Role: "user", Content: json.RawMessage(`"first"`)},
			{Role: "assistant", Content: json.RawMessage(`[{"type":"thinking","thinking":"private plan"}]`)},
			{Role: "user", Content: json.RawMessage(`"second"`)},
		},
	}

	out, err := AnthropicToChatCompletionsRequest(req)
	require.NoError(t, err)

	for _, m := range out.Messages {
		if m.Role != "assistant" {
			continue
		}
		require.False(t, isBlankChatContent(m.Content) && len(m.ToolCalls) == 0,
			"不得出现无 content、无 tool_calls 的 assistant 空壳: %+v", m)
	}

	payload, err := json.Marshal(out.Messages)
	require.NoError(t, err)
	require.NotContains(t, string(payload), `{"role":"assistant"}`, "空壳消息不得序列化到上游请求")
}
