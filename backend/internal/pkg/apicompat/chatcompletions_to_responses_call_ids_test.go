// FORK: Chat→Responses 历史 tool_call / tool_result 缺失或混合 ID 的配对用例（二开新增测试文件）。
package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// convertChatHistoryItems is a small helper shared by the call ID and
// arguments tests below.
func convertChatHistoryItems(t *testing.T, msgs []ChatMessage) []ResponsesInputItem {
	t.Helper()
	resp, err := ChatCompletionsToResponses(&ChatCompletionsRequest{Model: "gpt-4o", Messages: msgs})
	require.NoError(t, err)
	var items []ResponsesInputItem
	require.NoError(t, json.Unmarshal(resp.Input, &items))
	return items
}

// An id-less modern tool_call must still reach the upstream with a call_id, and
// its id-less tool result must claim the same value. Otherwise the Responses
// API sees a call without an output (or the reverse) and rejects the request.
func TestChatCompletionsToResponses_ToolCallWithoutIDsPaired(t *testing.T) {
	msgs := []ChatMessage{
		{Role: "user", Content: json.RawMessage(`"look it up"`)},
		{Role: "assistant", ToolCalls: []ChatToolCall{{
			Type:     "function",
			Function: ChatFunctionCall{Name: "lookup", Arguments: `{"id":1}`},
		}}},
		{Role: "tool", Content: json.RawMessage(`"found"`)},
	}

	items := convertChatHistoryItems(t, msgs)
	require.Len(t, items, 3)

	call, output := items[1], items[2]
	require.Equal(t, "function_call", call.Type)
	require.Equal(t, "function_call_output", output.Type)
	require.NotEmpty(t, call.CallID)
	require.NotEmpty(t, output.CallID)
	require.Equal(t, call.CallID, output.CallID)

	// The synthesized id must be deterministic across replays.
	require.Equal(t, items, convertChatHistoryItems(t, msgs))
}

// Parallel id-less calls and results are paired in call order.
func TestChatCompletionsToResponses_ParallelToolCallsWithoutIDsPaired(t *testing.T) {
	msgs := []ChatMessage{
		{Role: "user", Content: json.RawMessage(`"two lookups"`)},
		{Role: "assistant", ToolCalls: []ChatToolCall{
			{Type: "function", Function: ChatFunctionCall{Name: "lookup", Arguments: `{"id":1}`}},
			{Type: "function", Function: ChatFunctionCall{Name: "lookup", Arguments: `{"id":2}`}},
		}},
		{Role: "tool", Content: json.RawMessage(`"first"`)},
		{Role: "tool", Content: json.RawMessage(`"second"`)},
	}

	items := convertChatHistoryItems(t, msgs)
	require.Len(t, items, 5)
	require.Equal(t, "function_call", items[1].Type)
	require.Equal(t, "function_call", items[2].Type)
	require.Equal(t, "function_call_output", items[3].Type)
	require.Equal(t, "function_call_output", items[4].Type)

	require.NotEmpty(t, items[1].CallID)
	require.NotEmpty(t, items[2].CallID)
	require.NotEqual(t, items[1].CallID, items[2].CallID)
	require.Equal(t, items[1].CallID, items[3].CallID)
	require.Equal(t, items[2].CallID, items[4].CallID)
}

// Existing call ids must pass through byte-for-byte on both sides.
func TestChatCompletionsToResponses_ExplicitToolCallIDPreserved(t *testing.T) {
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
	require.Equal(t, "call_abc", items[1].CallID)
	require.Equal(t, "call_abc", items[2].CallID)
}

// An id-less tool result may also follow a call that did carry an id; the
// result must claim that existing id instead of inventing a new one.
func TestChatCompletionsToResponses_ToolResultWithoutIDClaimsCallID(t *testing.T) {
	msgs := []ChatMessage{
		{Role: "user", Content: json.RawMessage(`"q"`)},
		{Role: "assistant", ToolCalls: []ChatToolCall{{
			ID:       "call_real",
			Type:     "function",
			Function: ChatFunctionCall{Name: "lookup", Arguments: `{}`},
		}}},
		{Role: "tool", Name: "lookup", Content: json.RawMessage(`"ok"`)},
	}

	items := convertChatHistoryItems(t, msgs)
	require.Len(t, items, 3)
	require.Equal(t, "call_real", items[1].CallID)
	require.Equal(t, "call_real", items[2].CallID)
}

// FORK-ANCHOR: tool-result-claim-explicit-id-test（二开：混合显式/缺失 tool_result id 不得复用同一 call_id）
// 同一条 assistant 带多个 tool_call 时，显式带 tool_call_id 的结果要先算已应答，
// 后续缺 id 的结果只能领取下一个未应答的调用，不能复用已经回答过的 call_id。
func TestChatCompletionsToResponses_MixedExplicitAndMissingToolResultIDsPaired(t *testing.T) {
	msgs := []ChatMessage{
		{Role: "user", Content: json.RawMessage(`"two lookups"`)},
		{Role: "assistant", ToolCalls: []ChatToolCall{
			{ID: "call_explicit", Type: "function", Function: ChatFunctionCall{Name: "lookup", Arguments: `{"id":1}`}},
			{ID: "call_missing", Type: "function", Function: ChatFunctionCall{Name: "lookup", Arguments: `{"id":2}`}},
		}},
		{Role: "tool", ToolCallID: "call_explicit", Content: json.RawMessage(`"first"`)},
		{Role: "tool", Content: json.RawMessage(`"second"`)},
	}

	items := convertChatHistoryItems(t, msgs)
	require.Len(t, items, 5)
	require.Equal(t, "call_explicit", items[1].CallID)
	require.Equal(t, "call_missing", items[2].CallID)
	require.Equal(t, "call_explicit", items[3].CallID)
	require.Equal(t, "call_missing", items[4].CallID)
}

func TestChatToolArguments_ValidJSONByteUnchanged(t *testing.T) {
	for _, args := range []string{
		`{"b":2,"a":1}`,
		`{"nested":{"x":[1,2,3]}}`,
		`[]`,
		`"plain string"`,
		`  {"spaced": true}  `,
	} {
		require.Equal(t, args, chatToolArguments(args), "valid arguments must not be re-serialized: %s", args)
	}
}

func TestChatToolArguments_EmptyBecomesEmptyObject(t *testing.T) {
	require.Equal(t, "{}", chatToolArguments(""))
}

func TestChatToolArguments_InvalidJSONBecomesValid(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "truncated object", in: `{"a":1`, want: `{"a":1}`},
		{name: "truncated nested array", in: `{"a":[1,2`, want: `{"a":[1,2]}`},
		{name: "open string", in: `{"city":"Par`, want: `{"city":"Par"}`},
		{name: "trailing junk after object", in: `{"a":1} trailing`, want: `{"a":1}`},
		{name: "extra closing brace", in: `{"a":1}}`, want: `{"a":1}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := chatToolArguments(tc.in)
			require.True(t, json.Valid([]byte(got)), "output must be valid JSON: %s", got)
			require.NotEqual(t, tc.in, got)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestChatToolArguments_UnrepairableWrapped(t *testing.T) {
	for _, in := range []string{
		`not json`,
		`null`,
		`{"a":`,
		`{"a":1,`,
		`{"broken"`,
	} {
		got := chatToolArguments(in)
		require.True(t, json.Valid([]byte(got)), "output must be valid JSON: %s", got)
		require.NotEqual(t, in, got)

		var wrapped struct {
			Input *string `json:"input"`
		}
		require.NoError(t, json.Unmarshal([]byte(got), &wrapped))
		require.NotNil(t, wrapped.Input, "unrepairable arguments must be wrapped as {\"input\":...}")
		require.Equal(t, in, *wrapped.Input)
	}
}

// The conversion path must apply the same rules as chatToolArguments.
func TestChatCompletionsToResponses_ToolCallArgumentsRepaired(t *testing.T) {
	msgs := []ChatMessage{
		{Role: "user", Content: json.RawMessage(`"q"`)},
		{Role: "assistant", ToolCalls: []ChatToolCall{
			{ID: "call_1", Type: "function", Function: ChatFunctionCall{Name: "a", Arguments: `{"a":1`}},
			{ID: "call_2", Type: "function", Function: ChatFunctionCall{Name: "b", Arguments: `not json`}},
			{ID: "call_3", Type: "function", Function: ChatFunctionCall{Name: "c", Arguments: `{"pretty":true}`}},
			{ID: "call_4", Type: "function", Function: ChatFunctionCall{Name: "d", Arguments: ""}},
		}},
	}

	items := convertChatHistoryItems(t, msgs)
	require.Len(t, items, 5)
	for i := 1; i < 5; i++ {
		require.Equal(t, "function_call", items[i].Type)
		require.True(t, json.Valid([]byte(items[i].Arguments)), "arguments must be valid JSON: %s", items[i].Arguments)
	}
	require.Equal(t, `{"a":1}`, items[1].Arguments)
	require.Equal(t, `{"input":"not json"}`, items[2].Arguments)
	require.Equal(t, `{"pretty":true}`, items[3].Arguments)
	require.Equal(t, `{}`, items[4].Arguments)
}
