//go:build unit

// FORK: R→M 与 R→R 方向低危项第 2 批回归用例（R→M-02 非流式交错顺序、R→M-09 合成签名
// 信封丢弃、R→R-05 显式孤立工具结果维持既有口径、R→R-06 混合 tools 按项合并、
// R→R-08 字符串载荷 base64 降级）。

package apicompat

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// R→M-02：非流式 text→thinking→text 交错顺序与流式一致。
// ---------------------------------------------------------------------------

func TestAnthropicToResponsesResponse_NonStreamingTextThinkingTextOrder(t *testing.T) {
	resp := AnthropicToResponsesResponse(&AnthropicResponse{
		ID:    "msg_1",
		Model: "claude-sonnet-4-6",
		Content: []AnthropicContentBlock{
			{Type: "text", Text: "first"},
			{Type: "thinking", Thinking: "step", Signature: "sig_abc"},
			{Type: "text", Text: "second"},
		},
	})

	var types []string
	for _, output := range resp.Output {
		types = append(types, output.Type)
	}
	require.Equal(t, []string{"message", "reasoning", "message"}, types,
		"thinking 块前必须结算已累积的 text，输出顺序与流式一致")

	require.Len(t, resp.Output[0].Content, 1)
	require.Equal(t, "first", resp.Output[0].Content[0].Text)
	require.Equal(t, "step", resp.Output[1].Summary[0].Text)
	require.Len(t, resp.Output[2].Content, 1)
	require.Equal(t, "second", resp.Output[2].Content[0].Text)
}

// ---------------------------------------------------------------------------
// R→M-09：合成 thinking 签名 sub2api-native-thought-v1 的信封在解出时被丢弃，
// 不把网关自造签名发给真 Anthropic。
// ---------------------------------------------------------------------------

func TestResponsesToAnthropicRequest_SyntheticSignatureEnvelopeDropped(t *testing.T) {
	synthetic := encodeAnthropicThinking(AnthropicContentBlock{
		Type:      "thinking",
		Thinking:  "gateway internal",
		Signature: responsesBridgeSyntheticThinkingSignature,
	})
	real := encodeAnthropicThinking(AnthropicContentBlock{
		Type:      "thinking",
		Thinking:  "real upstream",
		Signature: "gAAAAABfake-signature",
	})

	input, err := json.Marshal([]ResponsesInputItem{
		{Type: "message", Role: "user", Content: json.RawMessage(`"think"`)},
		{Type: "reasoning", EncryptedContent: synthetic},
		{Type: "reasoning", EncryptedContent: real},
		{Type: "message", Role: "user", Content: json.RawMessage(`"again"`)},
	})
	require.NoError(t, err)

	converted, err := ResponsesToAnthropicRequest(&ResponsesRequest{Model: "claude-sonnet-4-6", Input: input})
	require.NoError(t, err)

	var thinkingCount int
	for _, msg := range converted.Messages {
		var blocks []AnthropicContentBlock
		if json.Unmarshal(msg.Content, &blocks) != nil {
			continue
		}
		for _, block := range blocks {
			if block.Type != "thinking" {
				continue
			}
			thinkingCount++
			require.NotEqual(t, responsesBridgeSyntheticThinkingSignature, block.Signature,
				"合成签名不得回放给上游")
			require.Equal(t, "real upstream", block.Thinking)
		}
	}
	require.Equal(t, 1, thinkingCount, "只保留真签名的 thinking 块")
}

// 真签名不受影响：非合成签名的信封原样还原。
func TestResponsesToAnthropicRequest_RealSignatureEnvelopeKept(t *testing.T) {
	envelope := encodeAnthropicThinking(AnthropicContentBlock{
		Type:      "thinking",
		Thinking:  "upstream thought",
		Signature: "gAAAAABreal",
	})
	input, err := json.Marshal([]ResponsesInputItem{
		{Type: "reasoning", EncryptedContent: envelope},
	})
	require.NoError(t, err)

	converted, err := ResponsesToAnthropicRequest(&ResponsesRequest{Model: "claude-sonnet-4-6", Input: input})
	require.NoError(t, err)
	require.Len(t, converted.Messages, 1)

	var blocks []AnthropicContentBlock
	require.NoError(t, json.Unmarshal(converted.Messages[0].Content, &blocks))
	require.Len(t, blocks, 1)
	require.Equal(t, "thinking", blocks[0].Type)
	require.Equal(t, "gAAAAABreal", blocks[0].Signature)
}

// ---------------------------------------------------------------------------
// R→R-05：显式 tool_call_id 找不到前置调用时维持既有口径——不合成配对调用，
// 孤立输出原样产出，交由出站 strict 清洗处理。本组用例锁定该现状，防止后续
// 误改为合成配对（合成会同时改变 R→R 与 C→M 两条链路，属产品裁决范围）。
// ---------------------------------------------------------------------------

func TestChatCompletionsToResponses_ExplicitOrphanToolResultNotPaired(t *testing.T) {
	msgs := []ChatMessage{
		{Role: "user", Content: json.RawMessage(`"hi"`)},
		{Role: "tool", ToolCallID: "call_missing", Name: "lookup", Content: json.RawMessage(`"orphan"`)},
	}

	items := convertChatHistoryItems(t, msgs)
	require.Len(t, items, 2)
	require.Equal(t, "user", items[0].Role)
	require.Equal(t, "function_call_output", items[1].Type)
	require.Equal(t, "call_missing", items[1].CallID)
	require.Equal(t, "orphan", items[1].Output)

	var calls int
	for _, item := range items {
		if item.Type == "function_call" {
			calls++
		}
	}
	require.Zero(t, calls, "显式 ID 孤立结果不得合成配对 function_call")
}

func TestChatCompletionsToResponses_ExplicitOrphanFunctionResultNotPaired(t *testing.T) {
	msgs := []ChatMessage{
		{Role: "user", Content: json.RawMessage(`"hi"`)},
		{Role: "function", ToolCallID: "call_legacy_orphan", Name: "legacy_lookup", Content: json.RawMessage(`"orphan"`)},
	}

	items := convertChatHistoryItems(t, msgs)
	require.Len(t, items, 2)
	require.Equal(t, "function_call_output", items[1].Type)
	require.Equal(t, "call_legacy_orphan", items[1].CallID)

	var calls int
	for _, item := range items {
		if item.Type == "function_call" {
			calls++
		}
	}
	require.Zero(t, calls, "显式 ID 孤立结果不得合成配对 function_call")
}

// 有前置调用的显式 ID 正常配对（既有行为不回归）。
func TestChatCompletionsToResponses_ExplicitToolResultWithPrecedingCallPaired(t *testing.T) {
	msgs := []ChatMessage{
		{Role: "user", Content: json.RawMessage(`"q"`)},
		{Role: "assistant", ToolCalls: []ChatToolCall{{
			ID:       "call_abc",
			Type:     "function",
			Function: ChatFunctionCall{Name: "lookup", Arguments: `{"a":1}`},
		}}},
		{Role: "tool", ToolCallID: "call_abc", Content: json.RawMessage(`"ok"`)},
	}

	items := convertChatHistoryItems(t, msgs)
	require.Len(t, items, 3)
	require.Equal(t, "function_call", items[1].Type)
	require.Equal(t, "call_abc", items[1].CallID)
	require.Equal(t, "function_call_output", items[2].Type)
	require.Equal(t, "call_abc", items[2].CallID)
}

// ---------------------------------------------------------------------------
// R→R-06：混合 tools 按项合并——Chat 形状项替换，原生项原位保留。
// ---------------------------------------------------------------------------

func TestConvertChatToolsToResponsesMerged_KeepsNativeToolsInPlace(t *testing.T) {
	rawTools := []any{
		map[string]any{"type": "function", "function": map[string]any{"name": "chat_tool", "parameters": map[string]any{"type": "object"}}},
		map[string]any{"type": "custom", "name": "native_custom"},
		map[string]any{"type": "namespace", "tools": []any{map[string]any{"type": "custom", "name": "child"}}},
		map[string]any{"type": "file_search"},
	}

	merged, ok := ConvertChatToolsToResponsesMerged(rawTools, nil)
	require.True(t, ok)
	require.Len(t, merged, 4)

	require.Equal(t, "function", merged[0].(map[string]any)["type"])
	require.Equal(t, "chat_tool", merged[0].(map[string]any)["name"])
	require.Equal(t, "custom", merged[1].(map[string]any)["type"])
	require.Equal(t, "native_custom", merged[1].(map[string]any)["name"])
	require.Equal(t, "namespace", merged[2].(map[string]any)["type"])
	require.Equal(t, "file_search", merged[3].(map[string]any)["type"])
}

func TestConvertChatToolsToResponsesMerged_AppendsLegacyFunctions(t *testing.T) {
	rawTools := []any{
		map[string]any{"type": "custom", "name": "native_custom"},
	}

	merged, ok := ConvertChatToolsToResponsesMerged(rawTools, []ChatFunction{
		{Name: "legacy_fn", Parameters: json.RawMessage(`{"type":"object"}`)},
	})
	require.True(t, ok)
	require.Len(t, merged, 2)
	require.Equal(t, "custom", merged[0].(map[string]any)["type"])
	require.Equal(t, "function", merged[1].(map[string]any)["type"])
	require.Equal(t, "legacy_fn", merged[1].(map[string]any)["name"])
}

// 纯原生 tools（无任何 Chat 形状项）返回 false，调用方保持原行为不重写。
func TestConvertChatToolsToResponsesMerged_NativeOnlyReportsFalse(t *testing.T) {
	rawTools := []any{
		map[string]any{"type": "custom", "name": "native_custom"},
		map[string]any{"type": "file_search"},
	}

	merged, ok := ConvertChatToolsToResponsesMerged(rawTools, nil)
	require.False(t, ok)
	require.Nil(t, merged)
}

// ---------------------------------------------------------------------------
// R→R-08：字符串载荷的 base64 降级。
// ---------------------------------------------------------------------------

func TestLegacySanitizeAnthropicMediaValue_Base64StringPayload(t *testing.T) {
	longPayload := strings.Repeat("ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789", 20)

	t.Run("data uri replaced", func(t *testing.T) {
		require.Equal(t, "[base64 payload omitted]",
			legacySanitizeAnthropicMediaValue("data:image/png;base64,"+longPayload))
	})

	t.Run("bare base64 over threshold replaced", func(t *testing.T) {
		require.Equal(t, "[base64 payload omitted]", legacySanitizeAnthropicMediaValue(longPayload))
	})

	t.Run("unknown type block payload replaced", func(t *testing.T) {
		value := legacySanitizeAnthropicMediaValue(map[string]any{
			"type": "custom_x",
			"data": "data:application/octet-stream;base64," + longPayload,
		})
		block := value.(map[string]any)
		require.Equal(t, "[base64 payload omitted]", block["data"])
	})

	t.Run("short text untouched", func(t *testing.T) {
		require.Equal(t, "base64 is an encoding scheme", legacySanitizeAnthropicMediaValue("base64 is an encoding scheme"))
	})

	t.Run("normal sentence with base64 word untouched", func(t *testing.T) {
		text := "The answer is encoded in base64 and here is a longer natural language sentence that stays intact."
		require.Equal(t, text, legacySanitizeAnthropicMediaValue(text))
	})

	t.Run("data uri without base64 marker untouched", func(t *testing.T) {
		require.Equal(t, "data:text/plain,hello", legacySanitizeAnthropicMediaValue("data:text/plain,hello"))
	})
}
