// FORK: R→C 流式 reasoning 项封口后迟到增量的一致性用例（二开新增测试文件）。
package apicompat

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// reasoning 项封口后上游又补发 reasoning_content 时，迟到文本只进 state，
// 不能再出现在 response.completed.output 的 reasoning summary 里：同一 item id
// 的 done 事件与终止输出必须是同一份文本。
func TestStream_ReasoningCompletedMatchesSealedTextAfterLateDelta(t *testing.T) {
	events := collectStreamEvents(t, []string{
		`{"choices":[{"index":0,"delta":{"reasoning_content":"plan"}}]}`,
		`{"choices":[{"index":0,"delta":{"content":"answer"}}]}`,
		`{"choices":[{"index":0,"delta":{"reasoning_content":" late extra"}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
	})

	var doneText string
	var doneCount int
	for _, e := range events {
		if e.Type == "response.reasoning_summary_text.done" {
			doneText = e.Text
			doneCount++
		}
	}
	require.Equal(t, 1, doneCount)
	require.Equal(t, "plan", doneText)

	completed := completedResponse(t, events)
	var reasoningItems int
	var reasoningText string
	for _, item := range completed.Output {
		if item.Type != "reasoning" {
			continue
		}
		reasoningItems++
		require.Len(t, item.Summary, 1)
		reasoningText = item.Summary[0].Text
	}
	require.Equal(t, 1, reasoningItems)
	require.Equal(t, doneText, reasoningText,
		"completed.output 的 reasoning 摘要必须与流内 reasoning_summary_text.done 的文本一致")
	require.NotContains(t, reasoningText, "late extra")
}

// 封口后迟到文本不能延长 reasoning 摘要，也不能改变正文项与输出顺序。
func TestStream_ReasoningLateDeltaAfterToolCallKeepsSealedSummary(t *testing.T) {
	events := collectStreamEvents(t, []string{
		`{"choices":[{"index":0,"delta":{"reasoning_content":"plan"}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_z","type":"function","function":{"name":"exec","arguments":"{}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"reasoning_content":"late"}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	})

	requireReasoningBeforeOtherItems(t, events)

	var doneText string
	for _, e := range events {
		if e.Type == "response.reasoning_summary_text.done" {
			doneText = e.Text
		}
	}
	require.Equal(t, "plan", doneText)

	completed := completedResponse(t, events)
	require.Len(t, completed.Output, 2)
	require.Equal(t, "reasoning", completed.Output[0].Type)
	require.Equal(t, doneText, completed.Output[0].Summary[0].Text)
	require.Equal(t, "function_call", completed.Output[1].Type)
	require.Equal(t, "call_z", completed.Output[1].CallID)
}
