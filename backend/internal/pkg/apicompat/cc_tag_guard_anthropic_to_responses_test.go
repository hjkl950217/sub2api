//go:build unit

package apicompat

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// tagGuardAnthToRespCollectStream feeds a fixed Anthropic event sequence into
// the streaming converter and returns every Responses event it produced.
func tagGuardAnthToRespCollectStream(events []AnthropicStreamEvent) []ResponsesStreamEvent {
	state := NewAnthropicEventToResponsesState()
	state.Model = "claude-sonnet-4-5"
	var out []ResponsesStreamEvent
	for i := range events {
		out = append(out, AnthropicEventToResponsesEvents(&events[i], state)...)
	}
	return out
}

func tagGuardAnthToRespTextDeltas(events []ResponsesStreamEvent) string {
	var text strings.Builder
	for _, evt := range events {
		if evt.Type == "response.output_text.delta" {
			text.WriteString(evt.Delta)
		}
	}
	return text.String()
}

func tagGuardAnthToRespSummaryDeltas(events []ResponsesStreamEvent) string {
	var summary strings.Builder
	for _, evt := range events {
		if evt.Type == "response.reasoning_summary_text.delta" {
			summary.WriteString(evt.Delta)
		}
	}
	return summary.String()
}

func tagGuardAnthToRespCompleted(t *testing.T, events []ResponsesStreamEvent) *ResponsesResponse {
	t.Helper()
	for i := range events {
		if events[i].Type == "response.completed" {
			require.NotNil(t, events[i].Response)
			return events[i].Response
		}
	}
	t.Fatalf("response.completed was not emitted")
	return nil
}

// TestTagGuardAnthToRespNonStreamingWholeTagBlock pins that a text block that
// is entirely a thinking tag becomes a reasoning item and leaves no visible
// output_text behind.
func TestTagGuardAnthToRespNonStreamingWholeTagBlock(t *testing.T) {
	for _, tag := range []string{"thinking", "think", "analysis", "reasoning"} {
		t.Run(tag, func(t *testing.T) {
			text := "<" + tag + ">secret</" + tag + ">"
			resp := AnthropicToResponsesResponse(&AnthropicResponse{
				Model:   "claude-sonnet-4-5",
				Content: []AnthropicContentBlock{{Type: "text", Text: text}},
			})
			require.Len(t, resp.Output, 1)
			item := resp.Output[0]
			require.Equal(t, "reasoning", item.Type)
			require.Equal(t, []ResponsesSummary{{Type: "summary_text", Text: "secret"}}, item.Summary)
			require.Empty(t, item.Content)
		})
	}
}

// TestTagGuardAnthToRespNonStreamingTagThenText pins that thinking tags are
// split from the surrounding visible text, with reasoning placed before the
// message item in both message-assembly branches.
func TestTagGuardAnthToRespNonStreamingTagThenText(t *testing.T) {
	for _, model := range []string{"claude-sonnet-4-5", "claude-sonnet-5-5"} {
		t.Run(model, func(t *testing.T) {
			resp := AnthropicToResponsesResponse(&AnthropicResponse{
				Model:   model,
				Content: []AnthropicContentBlock{{Type: "text", Text: "<thinking>secret</thinking>answer"}},
			})
			require.Len(t, resp.Output, 2)
			require.Equal(t, "reasoning", resp.Output[0].Type)
			require.Equal(t, []ResponsesSummary{{Type: "summary_text", Text: "secret"}}, resp.Output[0].Summary)
			require.Equal(t, "message", resp.Output[1].Type)
			require.Len(t, resp.Output[1].Content, 1)
			require.Equal(t, "answer", resp.Output[1].Content[0].Text)
		})
	}
}

// TestTagGuardAnthToRespNonStreamingMultipleTagPairs pins that several tag
// pairs each become their own reasoning item while the remaining text stays
// visible.
func TestTagGuardAnthToRespNonStreamingMultipleTagPairs(t *testing.T) {
	resp := AnthropicToResponsesResponse(&AnthropicResponse{
		Model:   "claude-sonnet-4-5",
		Content: []AnthropicContentBlock{{Type: "text", Text: "<thinking>first</thinking>\n<analysis>second</analysis>\nfinal"}},
	})
	require.Len(t, resp.Output, 3)
	require.Equal(t, "reasoning", resp.Output[0].Type)
	require.Equal(t, "first", resp.Output[0].Summary[0].Text)
	require.Equal(t, "reasoning", resp.Output[1].Type)
	require.Equal(t, "second", resp.Output[1].Summary[0].Text)
	require.Equal(t, "message", resp.Output[2].Type)
	require.Equal(t, "\n\nfinal", resp.Output[2].Content[0].Text)
}

// TestTagGuardAnthToRespNonStreamingPlainTextUnchanged pins that ordinary text
// passes through untouched.
func TestTagGuardAnthToRespNonStreamingPlainTextUnchanged(t *testing.T) {
	resp := AnthropicToResponsesResponse(&AnthropicResponse{
		Model:   "claude-sonnet-4-5",
		Content: []AnthropicContentBlock{{Type: "text", Text: "hello world"}},
	})
	require.Len(t, resp.Output, 1)
	require.Equal(t, "message", resp.Output[0].Type)
	require.Equal(t, "hello world", resp.Output[0].Content[0].Text)
}

// TestTagGuardAnthToRespNonStreamingCodeFenceUnchanged pins that tags inside a
// reply that does not start with a tag (here, a code fence) are not parsed.
func TestTagGuardAnthToRespNonStreamingCodeFenceUnchanged(t *testing.T) {
	const text = "Here:\n```\n<thinking>not a tag</thinking>\n```"
	resp := AnthropicToResponsesResponse(&AnthropicResponse{
		Model:   "claude-sonnet-4-5",
		Content: []AnthropicContentBlock{{Type: "text", Text: text}},
	})
	require.Len(t, resp.Output, 1)
	require.Equal(t, "message", resp.Output[0].Type)
	require.Equal(t, text, resp.Output[0].Content[0].Text)
}

// TestTagGuardAnthToRespStreamingRuneByRune pins the incremental path when the
// upstream streams the tag one rune at a time: nothing leaks into output_text
// and the whole thinking body lands in the reasoning summary.
func TestTagGuardAnthToRespStreamingRuneByRune(t *testing.T) {
	idx := 0
	events := []AnthropicStreamEvent{
		{Type: "message_start", Message: &AnthropicResponse{ID: "msg_1", Model: "claude-sonnet-4-5"}},
		{Type: "content_block_start", Index: &idx, ContentBlock: &AnthropicContentBlock{Type: "text"}},
	}
	for _, r := range "<thinking>secret</thinking>answer" {
		events = append(events, AnthropicStreamEvent{
			Type:  "content_block_delta",
			Index: &idx,
			Delta: &AnthropicDelta{Type: "text_delta", Text: string(r)},
		})
	}
	events = append(events,
		AnthropicStreamEvent{Type: "content_block_stop", Index: &idx},
		AnthropicStreamEvent{Type: "message_stop"},
	)

	out := tagGuardAnthToRespCollectStream(events)
	require.Equal(t, "answer", tagGuardAnthToRespTextDeltas(out))
	require.Equal(t, "secret", tagGuardAnthToRespSummaryDeltas(out))

	completed := tagGuardAnthToRespCompleted(t, out)
	var reasoningIdx, messageIdx = -1, -1
	for i, item := range completed.Output {
		if item.Type == "reasoning" && len(item.Summary) == 1 && item.Summary[0].Text == "secret" {
			reasoningIdx = i
		}
		if item.Type == "message" && len(item.Content) == 1 && item.Content[0].Text == "answer" {
			messageIdx = i
		}
		// No visible output may contain the thinking body.
		for _, part := range item.Content {
			require.NotContains(t, part.Text, "secret")
		}
	}
	require.NotEqual(t, -1, reasoningIdx, "reasoning item missing from completed output")
	require.NotEqual(t, -1, messageIdx, "visible message item missing from completed output")
	require.Less(t, reasoningIdx, messageIdx, "reasoning item must precede the message item")
}

// TestTagGuardAnthToRespStreamingTagThenText pins a chunked tag body followed
// by visible text in the same text block.
func TestTagGuardAnthToRespStreamingTagThenText(t *testing.T) {
	idx := 0
	out := tagGuardAnthToRespCollectStream([]AnthropicStreamEvent{
		{Type: "message_start", Message: &AnthropicResponse{ID: "msg_1", Model: "claude-sonnet-4-5"}},
		{Type: "content_block_start", Index: &idx, ContentBlock: &AnthropicContentBlock{Type: "text"}},
		{Type: "content_block_delta", Index: &idx, Delta: &AnthropicDelta{Type: "text_delta", Text: "<thinking>secret"}},
		{Type: "content_block_delta", Index: &idx, Delta: &AnthropicDelta{Type: "text_delta", Text: "</thinking>"}},
		{Type: "content_block_delta", Index: &idx, Delta: &AnthropicDelta{Type: "text_delta", Text: "answer"}},
		{Type: "content_block_stop", Index: &idx},
		{Type: "message_stop"},
	})
	require.Equal(t, "answer", tagGuardAnthToRespTextDeltas(out))
	require.Equal(t, "secret", tagGuardAnthToRespSummaryDeltas(out))
	require.NotContains(t, tagGuardAnthToRespTextDeltas(out), "secret")
}

// TestTagGuardAnthToRespStreamingToolCallFlush pins that pending guard text is
// released when the text block ends, before the tool call item is announced.
func TestTagGuardAnthToRespStreamingToolCallFlush(t *testing.T) {
	idx0, idx1 := 0, 1
	out := tagGuardAnthToRespCollectStream([]AnthropicStreamEvent{
		{Type: "message_start", Message: &AnthropicResponse{ID: "msg_1", Model: "claude-sonnet-4-5"}},
		{Type: "content_block_start", Index: &idx0, ContentBlock: &AnthropicContentBlock{Type: "text"}},
		// Whitespace keeps the guard in its deciding buffer.
		{Type: "content_block_delta", Index: &idx0, Delta: &AnthropicDelta{Type: "text_delta", Text: "  "}},
		{Type: "content_block_stop", Index: &idx0},
		{Type: "content_block_start", Index: &idx1, ContentBlock: &AnthropicContentBlock{Type: "tool_use", ID: "toolu_1", Name: "lookup"}},
		{Type: "content_block_delta", Index: &idx1, Delta: &AnthropicDelta{Type: "input_json_delta", PartialJSON: "{}"}},
		{Type: "content_block_stop", Index: &idx1},
		{Type: "message_stop"},
	})

	deltaPos, toolPos := -1, -1
	for i, evt := range out {
		if evt.Type == "response.output_text.delta" {
			if deltaPos < 0 {
				deltaPos = i
			}
			require.Equal(t, "  ", evt.Delta)
		}
		if evt.Type == "response.output_item.added" && evt.Item != nil && evt.Item.Type == "function_call" {
			toolPos = i
		}
	}
	require.NotEqual(t, -1, deltaPos, "guard buffer was not flushed before the tool call")
	require.NotEqual(t, -1, toolPos, "function_call item was not announced")
	require.Less(t, deltaPos, toolPos, "flushed text must precede the tool call item")
}

// TestTagGuardAnthToRespStreamingFinalizeFlush pins that finalization releases
// whatever the guard still holds.
func TestTagGuardAnthToRespStreamingFinalizeFlush(t *testing.T) {
	idx := 0
	state := NewAnthropicEventToResponsesState()
	state.Model = "claude-sonnet-4-5"

	var events []ResponsesStreamEvent
	feed := func(evt *AnthropicStreamEvent) {
		events = append(events, AnthropicEventToResponsesEvents(evt, state)...)
	}
	feed(&AnthropicStreamEvent{Type: "message_start", Message: &AnthropicResponse{ID: "msg_1", Model: "claude-sonnet-4-5"}})
	feed(&AnthropicStreamEvent{Type: "content_block_start", Index: &idx, ContentBlock: &AnthropicContentBlock{Type: "text"}})
	feed(&AnthropicStreamEvent{Type: "content_block_delta", Index: &idx, Delta: &AnthropicDelta{Type: "text_delta", Text: "  "}})

	events = append(events, FinalizeAnthropicResponsesStream(state)...)

	require.Equal(t, "  ", tagGuardAnthToRespTextDeltas(events))
	require.True(t, state.CompletedSent)
	completed := tagGuardAnthToRespCompleted(t, events)
	require.Len(t, completed.Output, 1)
	require.Equal(t, "message", completed.Output[0].Type)
	require.Equal(t, "  ", completed.Output[0].Content[0].Text)
}
