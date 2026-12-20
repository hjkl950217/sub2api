// FORK: C→R 方向第 2 轮修复回归测试（无法配对前置调用的孤立 tool/function 结果合成配对 function_call，不再产出空 call_id）。
package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestChatCompletionsToResponses_OrphanToolAndFunctionResultsGetPairedSyntheticCall(t *testing.T) {
	msgs := []ChatMessage{
		{Role: "user", Content: json.RawMessage(`"hi"`)},
		{Role: "tool", Name: "lookup", Content: json.RawMessage(`"tool orphan"`)},
		{Role: "function", Name: "legacy_lookup", Content: json.RawMessage(`"function orphan"`)},
	}
	items := convertChatHistoryItems(t, msgs)
	require.Len(t, items, 5)
	require.Equal(t, "user", items[0].Role)

	checkPair := func(call, output ResponsesInputItem, wantName, wantOutput string) {
		t.Helper()
		require.Equal(t, "function_call", call.Type)
		require.Equal(t, "function_call_output", output.Type)
		require.NotEmpty(t, call.CallID)
		require.Equal(t, call.CallID, output.CallID)
		require.Equal(t, wantName, call.Name)
		require.JSONEq(t, `{}`, call.Arguments)
		require.Equal(t, wantOutput, output.Output)
	}
	checkPair(items[1], items[2], "lookup", "tool orphan")
	checkPair(items[3], items[4], "legacy_lookup", "function orphan")
	require.NotEqual(t, items[1].CallID, items[3].CallID)
	require.Equal(t, items, convertChatHistoryItems(t, msgs), "synthetic pairing must be deterministic")
}

func TestChatCompletionsToResponses_OrphanToolResultWithoutNameOrContentStillPaired(t *testing.T) {
	msgs := []ChatMessage{
		{Role: "user", Content: json.RawMessage(`"hi"`)},
		{Role: "tool"},
	}
	items := convertChatHistoryItems(t, msgs)
	require.Len(t, items, 3)
	call, output := items[1], items[2]
	require.Equal(t, "function_call", call.Type)
	require.NotEmpty(t, call.CallID)
	require.Equal(t, "unknown_tool", call.Name)
	require.JSONEq(t, `{}`, call.Arguments)
	require.Equal(t, "function_call_output", output.Type)
	require.Equal(t, call.CallID, output.CallID)
	require.NotEmpty(t, output.Output)
}

func TestChatCompletionsToResponses_OrphanSyntheticCallIDAvoidsUsedIDs(t *testing.T) {
	msgs := []ChatMessage{
		{Role: "user", Content: json.RawMessage(`"hi"`)},
		{Role: "assistant", ToolCalls: []ChatToolCall{{
			ID:       "call_legacy_unmatched_1",
			Type:     "function",
			Function: ChatFunctionCall{Name: "other", Arguments: `{}`},
		}}},
		{Role: "function", Name: "lookup", Content: json.RawMessage(`"orphan"`)},
	}
	items := convertChatHistoryItems(t, msgs)
	require.Len(t, items, 4)
	require.Equal(t, "call_legacy_unmatched_1", items[1].CallID)
	syntheticCall, syntheticOutput := items[2], items[3]
	require.Equal(t, "function_call", syntheticCall.Type)
	require.NotEmpty(t, syntheticCall.CallID)
	require.NotEqual(t, "call_legacy_unmatched_1", syntheticCall.CallID)
	require.Equal(t, syntheticCall.CallID, syntheticOutput.CallID)
}
