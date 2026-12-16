// FORK: 合成 thinking 签名的请求侧剔除（常量与说明见 synthetic_thinking_signature.go）
package service

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func hasThinkingBlock(t *testing.T, body []byte) bool {
	t.Helper()
	var req map[string]any
	require.NoError(t, json.Unmarshal(body, &req))
	messages, ok := req["messages"].([]any)
	if !ok {
		return false
	}
	for _, msg := range messages {
		msgMap, ok := msg.(map[string]any)
		if !ok {
			continue
		}
		content, ok := msgMap["content"].([]any)
		if !ok {
			continue
		}
		for _, block := range content {
			blockMap, ok := block.(map[string]any)
			if !ok {
				continue
			}
			if blockMap["type"] == "thinking" {
				return true
			}
		}
	}
	return false
}

func thinkingHistoryBodyWithSignature(t *testing.T, signature string) []byte {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"model":    "claude-sonnet-4-5",
		"thinking": map[string]any{"type": "enabled", "budget_tokens": 1024},
		"messages": []any{
			map[string]any{"role": "user", "content": "hi"},
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "thinking", "thinking": "reason", "signature": signature},
				map[string]any{"type": "text", "text": "answer"},
			}},
		},
	})
	require.NoError(t, err)
	return body
}

func TestSyntheticThinkingSignatureRequestStrip(t *testing.T) {
	t.Run("strict strips synthetic signature", func(t *testing.T) {
		in := thinkingHistoryBodyWithSignature(t, syntheticThinkingSignature)
		out := FilterThinkingBlocks(in, "claude-sonnet-4-5")
		require.False(t, hasThinkingBlock(t, out))
		require.Contains(t, string(out), `"answer"`)

		needs, decided := thinkingBlocksNeedFiltering(in, false)
		require.True(t, decided)
		require.True(t, needs, "precheck must not skip a synthetic signature block")
	})

	t.Run("strict keeps real signature", func(t *testing.T) {
		in := thinkingHistoryBodyWithSignature(t, "real-signature")
		out := FilterThinkingBlocks(in, "claude-sonnet-4-5")
		require.Equal(t, string(in), string(out))
		require.True(t, hasThinkingBlock(t, out))
	})

	t.Run("strict strips empty signature", func(t *testing.T) {
		in := thinkingHistoryBodyWithSignature(t, "")
		out := FilterThinkingBlocks(in, "claude-sonnet-4-5")
		require.False(t, hasThinkingBlock(t, out))
	})

	t.Run("passback-required keeps synthetic signature", func(t *testing.T) {
		in := thinkingHistoryBodyWithSignature(t, syntheticThinkingSignature)
		out := FilterThinkingBlocks(in, "deepseek-v4-pro")
		require.Equal(t, string(in), string(out))
		require.True(t, hasThinkingBlock(t, out))
	})

	t.Run("unknown keeps synthetic signature", func(t *testing.T) {
		in := thinkingHistoryBodyWithSignature(t, syntheticThinkingSignature)
		out := FilterThinkingBlocks(in, "yi-large")
		require.Equal(t, string(in), string(out))
		require.True(t, hasThinkingBlock(t, out))
	})

	t.Run("strict 5.5 drops whole thinking history after synthetic block", func(t *testing.T) {
		in := []byte(`{"model":"claude-sonnet-5-5","thinking":{"type":"enabled"},"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"thinking","thinking":"old","signature":"` + syntheticThinkingSignature + `"},{"type":"text","text":"first"}]},{"role":"user","content":"again"},{"role":"assistant","content":[{"type":"thinking","thinking":"later","signature":"real-signature"},{"type":"text","text":"second"}]}]}`)
		out := FilterThinkingBlocks(in, "claude-sonnet-5-5")
		require.False(t, hasThinkingBlock(t, out))
		require.Contains(t, string(out), "second")
	})
}
