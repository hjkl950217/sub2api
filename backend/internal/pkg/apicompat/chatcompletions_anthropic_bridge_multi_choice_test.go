package apicompat

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestChatCompletionsChunkToAnthropicEvents_OnlyFirstChoice 验证上游 n>1 时
// 同一 chunk 里的非 0 候选不会被混进同一条 Anthropic 流。
func TestChatCompletionsChunkToAnthropicEvents_OnlyFirstChoice(t *testing.T) {
	state := NewChatCompletionsToAnthropicStreamState("multi-choice-model")
	var events []AnthropicStreamEvent

	events = append(events, ChatCompletionsChunkToAnthropicEvents(&ChatCompletionsChunk{
		ID: "chatcmpl-multi",
		Choices: []ChatChunkChoice{
			{Index: 0, Delta: ChatDelta{Content: strPtr("first-choice")}},
			{Index: 1, Delta: ChatDelta{Content: strPtr("second-choice")}},
		},
	}, state)...)
	events = append(events, ChatCompletionsChunkToAnthropicEvents(&ChatCompletionsChunk{
		Choices: []ChatChunkChoice{
			{Index: 1, Delta: ChatDelta{Content: strPtr("second-only")}},
		},
	}, state)...)
	events = append(events, FinalizeChatCompletionsAnthropicStream(state)...)

	var texts []string
	for _, e := range events {
		if e.Type == "content_block_delta" && e.Delta != nil {
			texts = append(texts, e.Delta.Text)
		}
	}
	require.Equal(t, []string{"first-choice"}, texts, "only the index 0 choice may reach the Anthropic stream")
	for _, e := range events {
		if e.Type == "content_block_delta" && e.Delta != nil {
			require.NotContains(t, e.Delta.Text, "second")
		}
	}
}

// TestChatCompletionsChunkToAnthropicEvents_UsageOnlyChunkKeepsUsage 验证
// index 过滤不会丢掉只有 usage、没有 choices 的尾包。
func TestChatCompletionsChunkToAnthropicEvents_UsageOnlyChunkKeepsUsage(t *testing.T) {
	state := NewChatCompletionsToAnthropicStreamState("usage-model")

	events := ChatCompletionsChunkToAnthropicEvents(&ChatCompletionsChunk{
		Choices: []ChatChunkChoice{{Index: 0, Delta: ChatDelta{Content: strPtr("hi")}}},
	}, state)
	events = append(events, ChatCompletionsChunkToAnthropicEvents(&ChatCompletionsChunk{
		Usage: &ChatUsage{PromptTokens: 11, CompletionTokens: 4, TotalTokens: 15},
	}, state)...)
	events = append(events, FinalizeChatCompletionsAnthropicStream(state)...)

	for _, e := range events {
		if e.Type == "message_delta" {
			require.Equal(t, 11, e.Usage.InputTokens)
			require.Equal(t, 4, e.Usage.OutputTokens)
			return
		}
	}
	t.Fatal("message_delta not emitted")
}
