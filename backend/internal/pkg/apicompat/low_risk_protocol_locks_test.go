//go:build unit

// FORK: 三协议互转评估低危项锁定用例（R→C N4 空 call_id function_call、R→C-14 空白思考标签
// completed、R→C-15 非法工具参数 incomplete、M→C MC-03/04/05/06 已知限制金样）。

package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// R→C N4：参数合法但 call_id 为空的 function_call 在源头跳过，不产出永远等不到响应的
// 空 id tool_call；其 output（同样缺 call_id）由 rc-skip-empty-call-id-function-output
// 跳过，最终消息列表不出现空 id tool_call、孤立 tool 消息或裸 tool 消息。
// ---------------------------------------------------------------------------

func TestResponsesInputToChatMessages_ValidEmptyCallIDFunctionCallSkipped(t *testing.T) {
	input := json.RawMessage(`[
		{"type":"function_call","call_id":"","name":"exec_command","arguments":"{}"},
		{"type":"function_call_output","call_id":"","output":"orphan result"},
		{"role":"user","content":"continue"}
	]`)
	messages, err := responsesInputToChatMessages("", input)
	require.NoError(t, err)
	require.Len(t, messages, 1, "空 call_id 的 function_call 与其 output 都不应进入消息列表")
	require.Equal(t, "user", messages[0].Role)
	for _, m := range messages {
		require.NotEqual(t, "tool", m.Role, "缺 call_id 的 output 不得产出裸 tool 消息")
		for _, tc := range m.ToolCalls {
			require.NotEmpty(t, tc.ID, "不得产出空 id 的 tool_call")
		}
	}
}

func TestResponsesInputToChatMessages_EmptyCallIDFunctionCallKeepsValidSiblings(t *testing.T) {
	input := json.RawMessage(`[
		{"type":"function_call","call_id":"","name":"exec_bad","arguments":"{}"},
		{"type":"function_call","call_id":"call_ok","name":"exec_ok","arguments":"{}"},
		{"type":"function_call_output","call_id":"call_ok","output":"ok result"},
		{"role":"user","content":"continue"}
	]`)
	messages, err := responsesInputToChatMessages("", input)
	require.NoError(t, err)
	var assistant *ChatMessage
	for i := range messages {
		if messages[i].Role == "assistant" && len(messages[i].ToolCalls) > 0 {
			assistant = &messages[i]
		}
	}
	require.NotNil(t, assistant, "合法 call_id 的兄弟调用必须保留")
	require.Len(t, assistant.ToolCalls, 1)
	require.Equal(t, "call_ok", assistant.ToolCalls[0].ID)
	require.Equal(t, "exec_ok", assistant.ToolCalls[0].Function.Name)
}

// ---------------------------------------------------------------------------
// R→C-14：正文只有空白思考标签（<thinking>   </thinking>）且无后续正文时，桥接层的
// 思考标签守卫把空白思考挂起抑制，completed 以空 output 收尾属合法形态（已知限制，
// 仅测试锁定，不改行为）。
// ---------------------------------------------------------------------------

func TestStream_BlankThinkingTagOnlyCompletesWithEmptyOutput(t *testing.T) {
	events := collectStreamEvents(t, []string{
		`{"choices":[{"index":0,"delta":{"content":"<thinking>   </thinking>"}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
	})

	for _, e := range events {
		if (e.Type == "response.output_item.added" || e.Type == "response.output_item.done") && e.Item != nil {
			require.NotEqual(t, "reasoning", e.Item.Type, "空白思考标签不应产生 reasoning 项事件")
		}
		require.NotContains(t, e.Type, "reasoning_summary", "空白思考标签不应产生 reasoning 摘要事件")
	}

	completed := completedResponse(t, events)
	require.Empty(t, completed.Output, "空白思考标签独白应以空 output 的 completed 收尾")
}

// ---------------------------------------------------------------------------
// R→C-15：非流式仅含非法工具参数调用（JSON 截断）时被丢弃，status 必须标记
// incomplete + invalid_tool_arguments，避免客户端收到 completed + 空消息而不知道
// 调用被丢弃；output 退化为空消息占位。
// ---------------------------------------------------------------------------

func TestChatCompletionsResponseToResponses_InvalidToolArgsOnlyMarksIncomplete(t *testing.T) {
	resp := &ChatCompletionsResponse{
		Model: "deepseek-v4-flash",
		Choices: []ChatChoice{{
			Message: ChatMessage{
				Role: "assistant",
				ToolCalls: []ChatToolCall{
					{ID: "call_bad", Type: "function", Function: ChatFunctionCall{Name: "exec_command", Arguments: `{"cmd": "ssh root@HOST`}},
				},
			},
			FinishReason: "stop",
		}},
	}

	out := ChatCompletionsResponseToResponses(resp, "deepseek-v4-flash", nil, nil, false, nil)
	require.Equal(t, "incomplete", out.Status)
	require.NotNil(t, out.IncompleteDetails)
	require.Equal(t, "invalid_tool_arguments", out.IncompleteDetails.Reason)
	require.Len(t, out.Output, 1, "非法调用被丢弃后应退化为空消息占位")
	require.Equal(t, "message", out.Output[0].Type)
}

// ---------------------------------------------------------------------------
// M→C MC-03（已知限制金样）：message_start 的 usage 恒为全 0，真实用量只在末尾
// message_delta 给出。Chat 上游的 usage 在收尾 chunk，message_start 阶段拿不到。
// ---------------------------------------------------------------------------

func TestChatCompletionsChunkToAnthropicEvents_MessageStartUsageAlwaysZero(t *testing.T) {
	events := collectAnthropicStreamEvents(t, []string{
		`{"choices":[{"index":0,"delta":{"content":"hi"}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":30,"total_tokens":130}}`,
	})

	var sawMessageStart, sawMessageDelta bool
	for _, e := range events {
		switch e.Type {
		case "message_start":
			sawMessageStart = true
			require.NotNil(t, e.Message)
			require.NotNil(t, e.Message.Usage)
			require.Equal(t, 0, e.Message.Usage.InputTokens, "message_start 的 input_tokens 恒为 0")
			require.Equal(t, 0, e.Message.Usage.OutputTokens, "message_start 的 output_tokens 恒为 0")
			require.Equal(t, 0, e.Message.Usage.CacheReadInputTokens)
			require.Equal(t, 0, e.Message.Usage.CacheCreationInputTokens)
		case "message_delta":
			sawMessageDelta = true
			require.NotNil(t, e.Usage)
			require.Equal(t, 100, e.Usage.InputTokens, "真实用量以 message_delta 为准")
			require.Equal(t, 30, e.Usage.OutputTokens)
		}
	}
	require.True(t, sawMessageStart)
	require.True(t, sawMessageDelta)
}

// ---------------------------------------------------------------------------
// M→C MC-04（有意设计金样）：Anthropic 的 cache_control 与 metadata.user_id 不在
// Chat Completions 协议内，本桥显式丢弃；system 文本本身保留。
// ---------------------------------------------------------------------------

func TestAnthropicToChatCompletionsRequest_DropsCacheControlAndMetadata(t *testing.T) {
	req := &AnthropicRequest{
		Model:     "gpt-4o",
		MaxTokens: 100,
		System:    json.RawMessage(`[{"type":"text","text":"you are helpful","cache_control":{"type":"ephemeral"}}]`),
		Metadata:  json.RawMessage(`{"user_id":"user_123"}`),
		Messages: []AnthropicMessage{
			{Role: "user", Content: json.RawMessage(`"hi"`)},
		},
	}

	out, err := AnthropicToChatCompletionsRequest(req)
	require.NoError(t, err)

	wire, err := json.Marshal(out)
	require.NoError(t, err)
	require.NotContains(t, string(wire), "cache_control", "cache_control 不得出现在 Chat 请求")
	require.NotContains(t, string(wire), "prompt_cache_options", "不得映射成 prompt_cache_options（待裁决项）")
	require.NotContains(t, string(wire), "user_123", "metadata.user_id 不得出现在 Chat 请求")

	require.GreaterOrEqual(t, len(out.Messages), 1)
	require.Equal(t, "system", out.Messages[0].Role, "system 文本本身应保留")
	require.Contains(t, string(out.Messages[0].Content), "you are helpful")
}

// ---------------------------------------------------------------------------
// M→C MC-05：completion_tokens_details.reasoning_tokens 映射到
// output_tokens_details.thinking_tokens，按 output_tokens 封顶；无明细时不产出该字段。
// 与 R→C-04 的 Responses 方向口径一致。
// ---------------------------------------------------------------------------

func TestChatUsageToAnthropicUsage_ReasoningTokensToOutputTokensDetails(t *testing.T) {
	t.Run("maps reasoning tokens", func(t *testing.T) {
		out := chatUsageToAnthropicUsage(&ChatUsage{
			PromptTokens:            100,
			CompletionTokens:        30,
			CompletionTokensDetails: &ChatTokenDetails{ReasoningTokens: 12},
		})
		require.NotNil(t, out.OutputTokensDetails)
		require.Equal(t, 12, out.OutputTokensDetails.ThinkingTokens)
	})

	t.Run("caps at completion tokens", func(t *testing.T) {
		out := chatUsageToAnthropicUsage(&ChatUsage{
			PromptTokens:            100,
			CompletionTokens:        30,
			CompletionTokensDetails: &ChatTokenDetails{ReasoningTokens: 50},
		})
		require.NotNil(t, out.OutputTokensDetails)
		require.Equal(t, 30, out.OutputTokensDetails.ThinkingTokens, "thinking_tokens 按 output_tokens 封顶")
	})

	t.Run("no details yields nil", func(t *testing.T) {
		out := chatUsageToAnthropicUsage(&ChatUsage{PromptTokens: 10, CompletionTokens: 5})
		require.Nil(t, out.OutputTokensDetails)
	})

	t.Run("stream message_delta carries output_tokens_details", func(t *testing.T) {
		state := NewChatCompletionsToAnthropicStreamState("m")
		var chunk ChatCompletionsChunk
		require.NoError(t, json.Unmarshal([]byte(`{"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":30,"total_tokens":130,"completion_tokens_details":{"reasoning_tokens":12}}}`), &chunk))
		events := ChatCompletionsChunkToAnthropicEvents(&chunk, state)
		events = append(events, FinalizeChatCompletionsAnthropicStream(state)...)
		var found bool
		for _, e := range events {
			if e.Type == "message_delta" {
				found = true
				require.NotNil(t, e.Usage)
				require.NotNil(t, e.Usage.OutputTokensDetails)
				require.Equal(t, 12, e.Usage.OutputTokensDetails.ThinkingTokens)
			}
		}
		require.True(t, found, "message_delta 必须存在")
	})
}

// ---------------------------------------------------------------------------
// M→C MC-06（已知限制/有意设计金样）：同 index 工具调用的 ID 以 announce
// （content_block_start）时为准——内部 state 会被后到的非空 ID 覆盖，但块一旦
// announce 不再重发 content_block_start，客户端可见 ID 保持不变。
// ---------------------------------------------------------------------------

func TestChatCompletionsChunkToAnthropicEvents_ToolIDFrozenAtAnnounce(t *testing.T) {
	events := collectAnthropicStreamEvents(t, []string{
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"get_weather","arguments":"{}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_b","function":{"arguments":""}}]}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	})

	tools := assembleToolUseBlocks(events)
	require.Len(t, tools, 1)
	require.Equal(t, "call_a", tools[0].ID, "客户端可见 ID 应保持 announce 时的 call_a，不被后到的 call_b 改写")

	var startIDs []string
	for _, e := range events {
		if e.Type == "content_block_start" && e.ContentBlock != nil && e.ContentBlock.Type == "tool_use" {
			startIDs = append(startIDs, e.ContentBlock.ID)
		}
	}
	require.Equal(t, []string{"call_a"}, startIDs, "announce 后不得因 ID 变化重发 content_block_start")
}

func TestChatCompletionsChunkToAnthropicEvents_ToolIDStablePlaceholder(t *testing.T) {
	events := collectAnthropicStreamEvents(t, []string{
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"type":"function","function":{"name":"get_weather","arguments":"{\"a\":"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	})

	tools := assembleToolUseBlocks(events)
	require.Len(t, tools, 1)
	require.NotEmpty(t, tools[0].ID, "全程无 ID 时应生成稳定占位 ID")
	require.Equal(t, "get_weather", tools[0].Name)

	var startCount int
	for _, e := range events {
		if e.Type == "content_block_start" && e.ContentBlock != nil && e.ContentBlock.Type == "tool_use" {
			startCount++
		}
	}
	require.Equal(t, 1, startCount, "占位 ID 全程稳定，不得重复 announce")
}
