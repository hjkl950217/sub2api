//go:build unit

package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// 合成 thinking 签名 sub2api-native-thought-v1 只是本桥给客户端补的占位值，
// 不是上游可回放的密文；把它当 reasoning.encrypted_content 发回上游会被拒。
func TestSyntheticSigFilterResponses_DropsSyntheticEncryptedContent(t *testing.T) {
	require.Equal(t, "sub2api-native-thought-v1", ccAnthropicBridgeSyntheticThinkingSignature)

	raw := json.RawMessage(`[
		{"type":"thinking","thinking":"native","signature":"sub2api-native-thought-v1"},
		{"type":"thinking","thinking":"real","signature":"gAAAAreal"},
		{"type":"text","text":"answer"}
	]`)
	items, err := anthropicAssistantToResponses(raw, "gpt-5.4")
	require.NoError(t, err)

	var encrypted []string
	for _, item := range items {
		if item.Type == "reasoning" {
			encrypted = append(encrypted, item.EncryptedContent)
		}
	}
	require.Equal(t, []string{"gAAAAreal"}, encrypted, "合成签名必须剔除，真密文仍保留")
}

func TestSyntheticSigFilterResponses_SyntheticOnlyLeavesNoReasoningItem(t *testing.T) {
	raw := json.RawMessage(`[
		{"type":"thinking","thinking":"native","signature":"sub2api-native-thought-v1"},
		{"type":"text","text":"answer"}
	]`)
	items, err := anthropicAssistantToResponses(raw, "gpt-5.4")
	require.NoError(t, err)

	for _, item := range items {
		require.NotEqual(t, "reasoning", item.Type, "只有合成签名时不得生成 reasoning 项")
	}
}
