//go:build unit

// FORK: 请求预过滤清空消息 content 后的占位文本块用例（避免向 Anthropic 上游发送空 content 数组）。

package service

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func requireMessageContentNonEmpty(t *testing.T, body []byte) {
	t.Helper()
	require.False(t, strings.Contains(string(body), `"content":[]`), "输出不得包含空 content 数组: %s", string(body))
	var req map[string]any
	require.NoError(t, json.Unmarshal(body, &req))
	msgs, ok := req["messages"].([]any)
	require.True(t, ok)
	for i, m := range msgs {
		msgMap, ok := m.(map[string]any)
		require.True(t, ok)
		content, ok := msgMap["content"].([]any)
		require.True(t, ok, "messages[%d] content 应为数组", i)
		require.NotEmpty(t, content, "messages[%d] content 不得为空", i)
	}
}

func TestStripEmptyTextBlocks_AllEmptyContentGetsPlaceholder(t *testing.T) {
	input := []byte(`{"messages":[` +
		`{"role":"user","content":[{"type":"text","text":""}]},` +
		`{"role":"assistant","content":[{"type":"text","text":""}]}]}`)

	out := StripEmptyTextBlocks(input)
	requireMessageContentNonEmpty(t, out)

	var req map[string]any
	require.NoError(t, json.Unmarshal(out, &req))
	msgs := req["messages"].([]any)
	require.Len(t, msgs, 2)

	userContent := msgs[0].(map[string]any)["content"].([]any)
	require.Len(t, userContent, 1)
	userBlock := userContent[0].(map[string]any)
	require.Equal(t, "text", userBlock["type"])
	require.Equal(t, "(content removed)", userBlock["text"])

	assistantContent := msgs[1].(map[string]any)["content"].([]any)
	require.Len(t, assistantContent, 1)
	assistantBlock := assistantContent[0].(map[string]any)
	require.Equal(t, "text", assistantBlock["type"])
	require.Equal(t, "(assistant content removed)", assistantBlock["text"])
}

func TestStripEmptyTextBlocks_OriginalEmptyContentGetsPlaceholder(t *testing.T) {
	input := []byte(`{"messages":[` +
		`{"role":"user","content":[]},` +
		`{"role":"assistant","content":[]}]}`)

	out := StripEmptyTextBlocks(input)
	requireMessageContentNonEmpty(t, out)

	var req map[string]any
	require.NoError(t, json.Unmarshal(out, &req))
	msgs := req["messages"].([]any)
	require.Len(t, msgs, 2)

	userContent := msgs[0].(map[string]any)["content"].([]any)
	require.Len(t, userContent, 1)
	userBlock := userContent[0].(map[string]any)
	require.Equal(t, "text", userBlock["type"])
	require.Equal(t, "(content removed)", userBlock["text"])

	assistantContent := msgs[1].(map[string]any)["content"].([]any)
	require.Len(t, assistantContent, 1)
	assistantBlock := assistantContent[0].(map[string]any)
	require.Equal(t, "text", assistantBlock["type"])
	require.Equal(t, "(assistant content removed)", assistantBlock["text"])
}

func TestStripEmptyTextBlocks_OriginalEmptyNestedToolResultGetsPlaceholder(t *testing.T) {
	input := []byte(`{"messages":[{"role":"user","content":[` +
		`{"type":"tool_result","tool_use_id":"t1","content":[]}]}]}`)

	out := StripEmptyTextBlocks(input)
	require.False(t, strings.Contains(string(out), `"content":[]`), "嵌套 content 不得为空数组: %s", string(out))

	var req map[string]any
	require.NoError(t, json.Unmarshal(out, &req))
	msgs := req["messages"].([]any)
	require.Len(t, msgs, 1)
	content := msgs[0].(map[string]any)["content"].([]any)
	require.Len(t, content, 1)
	toolResult := content[0].(map[string]any)
	require.Equal(t, "tool_result", toolResult["type"])
	require.Equal(t, "t1", toolResult["tool_use_id"])
	nestedContent := toolResult["content"].([]any)
	require.Len(t, nestedContent, 1)
	nestedBlock := nestedContent[0].(map[string]any)
	require.Equal(t, "text", nestedBlock["type"])
	require.Equal(t, "(content removed)", nestedBlock["text"])
}

func TestStripEmptyTextBlocks_NestedToolResultAllEmptyGetsPlaceholder(t *testing.T) {
	input := []byte(`{"messages":[{"role":"user","content":[` +
		`{"type":"tool_result","tool_use_id":"t1","content":[{"type":"text","text":""}]}]}]}`)

	out := StripEmptyTextBlocks(input)
	require.False(t, strings.Contains(string(out), `"content":[]`), "嵌套 content 也不得为空数组: %s", string(out))

	var req map[string]any
	require.NoError(t, json.Unmarshal(out, &req))
	msgs := req["messages"].([]any)
	require.Len(t, msgs, 1)
	content := msgs[0].(map[string]any)["content"].([]any)
	require.Len(t, content, 1)
	toolResult := content[0].(map[string]any)
	require.Equal(t, "tool_result", toolResult["type"])
	require.Equal(t, "t1", toolResult["tool_use_id"])
	nestedContent := toolResult["content"].([]any)
	require.Len(t, nestedContent, 1)
	nestedBlock := nestedContent[0].(map[string]any)
	require.Equal(t, "text", nestedBlock["type"])
	require.Equal(t, "(content removed)", nestedBlock["text"])
}

func TestFilterThinkingBlocks_OnlyUnsignedThinkingGetsPlaceholder(t *testing.T) {
	t.Run("assistant only unsigned thinking", func(t *testing.T) {
		input := []byte(`{"model":"claude-sonnet-4-5","thinking":{"type":"enabled","budget_tokens":1024},"messages":[` +
			`{"role":"user","content":[{"type":"text","text":"hi"}]},` +
			`{"role":"assistant","content":[{"type":"thinking","thinking":"internal","signature":""}]}]}`)

		out := FilterThinkingBlocks(input, "claude-sonnet-4-5")
		requireMessageContentNonEmpty(t, out)

		var req map[string]any
		require.NoError(t, json.Unmarshal(out, &req))
		msgs := req["messages"].([]any)
		require.Len(t, msgs, 2)
		assistantContent := msgs[1].(map[string]any)["content"].([]any)
		require.Len(t, assistantContent, 1)
		block := assistantContent[0].(map[string]any)
		require.Equal(t, "text", block["type"])
		require.Equal(t, "(assistant content removed)", block["text"])
	})

	t.Run("user only thinking block", func(t *testing.T) {
		input := []byte(`{"model":"claude-sonnet-4-5","messages":[` +
			`{"role":"user","content":[{"type":"thinking","thinking":"internal","signature":""}]}]}`)

		out := FilterThinkingBlocks(input, "claude-sonnet-4-5")
		requireMessageContentNonEmpty(t, out)

		var req map[string]any
		require.NoError(t, json.Unmarshal(out, &req))
		msgs := req["messages"].([]any)
		require.Len(t, msgs, 1)
		content := msgs[0].(map[string]any)["content"].([]any)
		require.Len(t, content, 1)
		block := content[0].(map[string]any)
		require.Equal(t, "text", block["type"])
		require.Equal(t, "(content removed)", block["text"])
	})
}
