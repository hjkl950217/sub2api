package apicompat

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// 非流式：上游把整段 reasoning 原样复制到 content 时，只保留 reasoning 项，
// 不再同时产出文本相同的 message 项。
func TestChatCompletionsResponseToResponses_DuplicatedReasoningNotCopiedToMessage(t *testing.T) {
	resp := &ChatCompletionsResponse{
		ID: "chatcmpl-dup",
		Choices: []ChatChoice{{
			Index: 0,
			Message: ChatMessage{
				Role:             "assistant",
				ReasoningContent: "whole thought",
				Content:          json.RawMessage(`"whole thought"`),
			},
			FinishReason: "stop",
		}},
	}

	out := ChatCompletionsResponseToResponses(resp, "deepseek-v4", nil, nil, false, nil)
	require.Len(t, out.Output, 1)
	require.Equal(t, "reasoning", out.Output[0].Type)
	require.Equal(t, "whole thought", out.Output[0].Summary[0].Text)
}

// 流式：content 逐段拼起来与 reasoning 完全相同时，不得再输出可见正文。
func TestStream_DuplicatedReasoningNotCopiedToMessage(t *testing.T) {
	events := collectStreamEvents(t, []string{
		`{"choices":[{"index":0,"delta":{"reasoning_content":"step1 "}}]}`,
		`{"choices":[{"index":0,"delta":{"reasoning_content":"step2"}}]}`,
		`{"choices":[{"index":0,"delta":{"content":"step1 "}}]}`,
		`{"choices":[{"index":0,"delta":{"content":"step2"}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
	})

	var reasoningDeltas, textDeltas []string
	var messageAdded, messageDone bool
	var completed *ResponsesResponse
	for i := range events {
		e := &events[i]
		switch e.Type {
		case "response.reasoning_summary_text.delta":
			reasoningDeltas = append(reasoningDeltas, e.Delta)
		case "response.output_text.delta":
			textDeltas = append(textDeltas, e.Delta)
		case "response.output_item.added":
			if e.Item != nil && e.Item.Type == "message" {
				messageAdded = true
			}
		case "response.output_item.done":
			if e.Item != nil && e.Item.Type == "message" {
				messageDone = true
			}
		case "response.completed":
			completed = e.Response
		}
	}
	require.Equal(t, "step1 step2", strings.Join(reasoningDeltas, ""))
	require.Empty(t, textDeltas, "与 reasoning 完全相同的正文不应作为可见文本增量下发")
	require.False(t, messageAdded, "重复推理不应打开 message 项")
	require.False(t, messageDone, "重复推理不应关闭 message 项")
	require.NotNil(t, completed)
	require.Len(t, completed.Output, 1)
	require.Equal(t, "reasoning", completed.Output[0].Type)
	require.Equal(t, "step1 step2", completed.Output[0].Summary[0].Text)
}

// 流式：正文只要与 reasoning 有差异（哪怕只多一个字），仍按普通可见文本放行。
func TestStream_DivergentContentAfterReasoningStillVisible(t *testing.T) {
	events := collectStreamEvents(t, []string{
		`{"choices":[{"index":0,"delta":{"reasoning_content":"step1 step2"}}]}`,
		`{"choices":[{"index":0,"delta":{"content":"step1 "}}]}`,
		`{"choices":[{"index":0,"delta":{"content":"step2!"}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
	})

	var reasoningDeltas, textDeltas []string
	for _, e := range events {
		switch e.Type {
		case "response.reasoning_summary_text.delta":
			reasoningDeltas = append(reasoningDeltas, e.Delta)
		case "response.output_text.delta":
			textDeltas = append(textDeltas, e.Delta)
		}
	}
	require.Equal(t, "step1 step2", strings.Join(reasoningDeltas, ""))
	require.Equal(t, "step1 step2!", strings.Join(textDeltas, ""))
}
