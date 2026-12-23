package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// responsesToAnthropicToolUseInput 构造「user 文本 + function_call」输入，
// 返回转出的 tool_use.input。arguments 按原始字符串放入历史。
func responsesToAnthropicToolUseInput(t *testing.T, arguments string) json.RawMessage {
	t.Helper()
	payload, err := json.Marshal([]map[string]any{
		{"type": "message", "role": "user", "content": "run"},
		{"type": "function_call", "call_id": "call_1", "name": "lookup", "arguments": arguments},
		{"type": "function_call_output", "call_id": "call_1", "output": "ok"},
	})
	require.NoError(t, err)

	out, err := ResponsesToAnthropicRequest(&ResponsesRequest{Model: "claude-sonnet-4-6", Input: payload})
	require.NoError(t, err)
	for _, m := range out.Messages {
		for _, b := range parseContentBlocks(m.Content) {
			if b.Type == "tool_use" {
				require.NotNil(t, b.Input, "tool_use.input 不能为空")
				return b.Input
			}
		}
	}
	t.Fatal("未找到 tool_use 块")
	return nil
}

func TestResponsesToAnthropic_FunctionCallArgumentsValidPreserved(t *testing.T) {
	input := responsesToAnthropicToolUseInput(t, `{"city":"Phoenix","limit":3}`)
	require.Equal(t, `{"city":"Phoenix","limit":3}`, string(input))
}

func TestResponsesToAnthropic_FunctionCallArgumentsEmptyBecomesObject(t *testing.T) {
	input := responsesToAnthropicToolUseInput(t, "")
	require.Equal(t, `{}`, string(input))
}

func TestResponsesToAnthropic_FunctionCallArgumentsInvalidBecomesValidJSON(t *testing.T) {
	cases := []struct {
		name string
		args string
	}{
		{"truncated object", `{"cmd":"ls"`},
		{"not json", `not json`},
		{"null", `null`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			input := responsesToAnthropicToolUseInput(t, tc.args)
			require.True(t, json.Valid(input), "tool_use.input 必须是合法 JSON，实际为 %s", input)

			var obj map[string]any
			require.NoError(t, json.Unmarshal(input, &obj), "tool_use.input 应该是对象")
		})
	}

	// 截断对象走保守修复，内容不能丢。
	input := responsesToAnthropicToolUseInput(t, `{"cmd":"ls"`)
	var repaired map[string]any
	require.NoError(t, json.Unmarshal(input, &repaired))
	require.Equal(t, "ls", repaired["cmd"])
}

func TestResponsesToAnthropic_UserContentObjectDegradesToString(t *testing.T) {
	messages := responsesToAnthropicMessages(t, `[
		{"type":"message","role":"user","content":{"text":"hi"}}
	]`)

	requireAnthropicMessagesAreSendable(t, messages)
	require.Len(t, messages, 1)
	var s string
	require.NoError(t, json.Unmarshal(messages[0].Content, &s))
	require.Equal(t, `{"text":"hi"}`, s)
}

func TestResponsesToAnthropic_AssistantContentObjectDegradesToString(t *testing.T) {
	messages := responsesToAnthropicMessages(t, `[
		{"type":"message","role":"user","content":"ping"},
		{"type":"message","role":"assistant","content":{"text":"hi"}}
	]`)

	requireAnthropicMessagesAreSendable(t, messages)
	require.Len(t, messages, 2)
	require.Equal(t, "assistant", messages[1].Role)
	var s string
	require.NoError(t, json.Unmarshal(messages[1].Content, &s))
	require.Equal(t, `{"text":"hi"}`, s)
}

func TestResponsesContentFallbackHandlesScalars(t *testing.T) {
	for _, raw := range []string{`{"text":"hi"}`, `42`, `true`} {
		user, err := convertResponsesUserToAnthropicContent(json.RawMessage(raw), false)
		require.NoError(t, err)
		require.True(t, json.Valid(user), "user content 必须是合法 JSON: %s", user)
		var userStr string
		require.NoError(t, json.Unmarshal(user, &userStr))
		require.Equal(t, raw, userStr)

		assistant, err := convertResponsesAssistantToAnthropicContent(json.RawMessage(raw))
		require.NoError(t, err)
		require.True(t, json.Valid(assistant), "assistant content 必须是合法 JSON: %s", assistant)
		var assistantStr string
		require.NoError(t, json.Unmarshal(assistant, &assistantStr))
		require.Equal(t, raw, assistantStr)
	}
}

func TestResponsesToAnthropic_FunctionCallArgumentsNonObjectWrapped(t *testing.T) {
	cases := []struct {
		name      string
		arguments string
		wantInput string
	}{
		{"number", `123`, "123"},
		{"json string", `"text"`, `"text"`},
		{"bool", `true`, "true"},
		{"array", `[1,2]`, "[1,2]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			input := responsesToAnthropicToolUseInput(t, tc.arguments)

			var obj map[string]any
			require.NoError(t, json.Unmarshal(input, &obj), "tool_use.input 必须是 JSON 对象，实际为 %s", input)
			require.Equal(t, tc.wantInput, obj["input"], "原值应保留在 input 字段")
		})
	}
}

func TestResponsesToAnthropic_ToolChoiceInvalidDegradesToAuto(t *testing.T) {
	for _, raw := range []string{`"mystery"`, `{"type":"mystery"}`, `{"type":"function","name":""}`, `null`} {
		out, err := ResponsesToAnthropicRequest(&ResponsesRequest{
			Model:      "claude-sonnet-4-6",
			Input:      json.RawMessage(`"hello"`),
			ToolChoice: json.RawMessage(raw),
		})
		require.NoError(t, err)
		require.JSONEq(t, `{"type":"auto"}`, string(out.ToolChoice), "raw=%s", raw)
	}
}

func TestResponsesToAnthropic_ToolChoiceAnthropicObjectPreserved(t *testing.T) {
	raw := `{"type":"any","disable_parallel_tool_use":true}`
	out, err := ResponsesToAnthropicRequest(&ResponsesRequest{
		Model:      "claude-sonnet-4-6",
		Input:      json.RawMessage(`"hello"`),
		ToolChoice: json.RawMessage(raw),
	})
	require.NoError(t, err)
	require.JSONEq(t, raw, string(out.ToolChoice))
}
