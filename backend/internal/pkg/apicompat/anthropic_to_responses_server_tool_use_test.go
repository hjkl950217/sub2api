//go:build unit

// FORK: server_tool_use / web_search_tool_result / citations_delta 映射用例
// （C-M-13：web_search_call 生命周期事件、stray input_json_delta 守卫、非流式配对）。

package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func serverToolUseStreamEvents(t *testing.T, blockInput json.RawMessage, partials []string) []ResponsesStreamEvent {
	t.Helper()
	state := NewAnthropicEventToResponsesState()
	var all []ResponsesStreamEvent
	all = append(all, AnthropicEventToResponsesEvents(&AnthropicStreamEvent{
		Type:    "message_start",
		Message: &AnthropicResponse{ID: "msg_srv", Model: "claude-sonnet-4-5"},
	}, state)...)
	all = append(all, AnthropicEventToResponsesEvents(&AnthropicStreamEvent{
		Type: "content_block_start",
		ContentBlock: &AnthropicContentBlock{
			Type:  "server_tool_use",
			ID:    "srvtoolu_01",
			Name:  "web_search",
			Input: blockInput,
		},
	}, state)...)
	for _, partial := range partials {
		all = append(all, AnthropicEventToResponsesEvents(&AnthropicStreamEvent{
			Type:  "content_block_delta",
			Delta: &AnthropicDelta{Type: "input_json_delta", PartialJSON: partial},
		}, state)...)
	}
	all = append(all, AnthropicEventToResponsesEvents(&AnthropicStreamEvent{Type: "content_block_stop"}, state)...)
	all = append(all, AnthropicEventToResponsesEvents(&AnthropicStreamEvent{Type: "message_stop"}, state)...)
	return all
}

// 流式 server_tool_use（web_search）→ 块起点不再立即发生命周期（C-M-13 配对改造：
// 先压入 pending），web_search_tool_result 到达后才发完整生命周期，done 项带配对到的 sources。
func TestAnthropicToResponses_StreamServerToolUseEmitsWebSearchCall(t *testing.T) {
	state := NewAnthropicEventToResponsesState()
	var events []ResponsesStreamEvent
	feed := func(evt *AnthropicStreamEvent) {
		events = append(events, AnthropicEventToResponsesEvents(evt, state)...)
	}

	feed(&AnthropicStreamEvent{
		Type:    "message_start",
		Message: &AnthropicResponse{ID: "msg_srv", Model: "claude-sonnet-4-5"},
	})
	feed(&AnthropicStreamEvent{
		Type: "content_block_start",
		ContentBlock: &AnthropicContentBlock{
			Type:  "server_tool_use",
			ID:    "srvtoolu_01",
			Name:  "web_search",
			Input: json.RawMessage(`{"query":"weather in paris"}`),
		},
	})
	// 块起点到 content_block_stop 之间不得出现 web_search_call 生命周期事件。
	for _, e := range events {
		switch e.Type {
		case "response.web_search_call.in_progress", "response.web_search_call.searching", "response.web_search_call.completed":
			t.Fatalf("server_tool_use 块起点不得立即发射 web_search_call 生命周期: %v", e)
		}
	}
	feed(&AnthropicStreamEvent{Type: "content_block_stop"})
	require.NotEmpty(t, events, "前置事件不应为空")

	// web_search_tool_result 到达后才发射完整生命周期。
	feed(&AnthropicStreamEvent{
		Type: "content_block_start",
		ContentBlock: &AnthropicContentBlock{
			Type:      "web_search_tool_result",
			ToolUseID: "srvtoolu_01",
			Content:   json.RawMessage(`[{"type":"web_search_result","url":"https://example.com","title":"Example"}]`),
		},
	})
	feed(&AnthropicStreamEvent{Type: "content_block_stop"})
	feed(&AnthropicStreamEvent{Type: "message_stop"})

	var sawLifecycle, sawOutputItemDone bool
	for _, e := range events {
		switch e.Type {
		case "response.web_search_call.in_progress", "response.web_search_call.searching", "response.web_search_call.completed":
			sawLifecycle = true
		case "response.output_item.done":
			if e.Item != nil && e.Item.Type == "web_search_call" {
				sawOutputItemDone = true
				require.NotNil(t, e.Item.Action)
				require.Equal(t, "search", e.Item.Action.Type)
				require.Equal(t, "weather in paris", e.Item.Action.Query)
				require.NotEmpty(t, e.Item.Action.Sources, "配对后 done 项应带 sources")
				var sources []map[string]any
				require.NoError(t, json.Unmarshal(e.Item.Action.Sources, &sources))
				require.Len(t, sources, 1)
				require.Equal(t, "https://example.com", sources[0]["url"])
			}
		}
	}
	require.True(t, sawLifecycle, "result 到达后缺少 web_search_call 生命周期事件: %v", events)
	require.True(t, sawOutputItemDone, "缺少 web_search_call output_item.done")
}

// server_tool_use 后跟 input_json_delta：stray delta 不得发出
// function_call_arguments.delta（守卫：当前项不是 function_call 时丢弃）。
func TestAnthropicToResponses_StreamServerToolUseStrayInputDeltaGuarded(t *testing.T) {
	events := serverToolUseStreamEvents(t, json.RawMessage(`{"query":"q"}`), []string{`{"queries":`, `["q"]}`})
	for _, e := range events {
		require.NotEqual(t, "response.function_call_arguments.delta", e.Type, "stray delta 泄漏: %v", e)
	}
}

// 非流式 server_tool_use → outputs 含 web_search_call 项；
// 后续 web_search_tool_result 的 sources 并入该项 Action.Sources。
func TestAnthropicToResponses_NonStreamServerToolUseWithResultSources(t *testing.T) {
	resp := &AnthropicResponse{
		ID:    "msg_ns",
		Model: "claude-sonnet-4-5",
		Content: []AnthropicContentBlock{
			{
				Type:  "server_tool_use",
				ID:    "srvtoolu_01",
				Name:  "web_search",
				Input: json.RawMessage(`{"query":"weather"}`),
			},
			{
				Type:      "web_search_tool_result",
				ToolUseID: "srvtoolu_01",
				Content:   json.RawMessage(`[{"type":"web_search_result","url":"https://example.com","title":"Example"}]`),
			},
		},
		Usage: AnthropicUsage{InputTokens: 5, OutputTokens: 3},
	}
	out := AnthropicToResponsesResponse(resp)

	var ws *ResponsesOutput
	for i := range out.Output {
		if out.Output[i].Type == "web_search_call" {
			ws = &out.Output[i]
		}
	}
	require.NotNil(t, ws, "outputs 缺 web_search_call: %+v", out.Output)
	require.NotNil(t, ws.Action)
	require.Equal(t, "search", ws.Action.Type)
	require.Equal(t, "weather", ws.Action.Query)
	require.NotEmpty(t, ws.Action.Sources, "sources 未并入 web_search_call")
	var sources []map[string]any
	require.NoError(t, json.Unmarshal(ws.Action.Sources, &sources))
	require.Len(t, sources, 1)
	require.Equal(t, "https://example.com", sources[0]["url"])
}

// 非 web_search 名的 server_tool_use（如 code_execution）忽略，不产生任何输出项或事件。
func TestAnthropicToResponses_NonStreamServerToolUseOtherNameIgnored(t *testing.T) {
	resp := &AnthropicResponse{
		ID:    "msg_ce",
		Model: "claude-sonnet-4-5",
		Content: []AnthropicContentBlock{
			{Type: "server_tool_use", ID: "srvtoolu_02", Name: "code_execution", Input: json.RawMessage(`{}`)},
			{Type: "text", Text: "answer"},
		},
		Usage: AnthropicUsage{InputTokens: 5, OutputTokens: 3},
	}
	out := AnthropicToResponsesResponse(resp)
	for _, item := range out.Output {
		require.NotEqual(t, "web_search_call", item.Type)
	}
}

func TestAnthropicToResponses_StreamServerToolUseOtherNameIgnored(t *testing.T) {
	state := NewAnthropicEventToResponsesState()
	var all []ResponsesStreamEvent
	all = append(all, AnthropicEventToResponsesEvents(&AnthropicStreamEvent{
		Type:    "message_start",
		Message: &AnthropicResponse{ID: "msg_ce2", Model: "claude-sonnet-4-5"},
	}, state)...)
	all = append(all, AnthropicEventToResponsesEvents(&AnthropicStreamEvent{
		Type: "content_block_start",
		ContentBlock: &AnthropicContentBlock{
			Type:  "server_tool_use",
			ID:    "srvtoolu_03",
			Name:  "code_execution",
			Input: json.RawMessage(`{}`),
		},
	}, state)...)
	all = append(all, AnthropicEventToResponsesEvents(&AnthropicStreamEvent{Type: "content_block_stop"}, state)...)
	all = append(all, AnthropicEventToResponsesEvents(&AnthropicStreamEvent{Type: "message_stop"}, state)...)

	for _, e := range all {
		switch e.Type {
		case "response.web_search_call.in_progress", "response.web_search_call.searching", "response.web_search_call.completed":
			t.Fatalf("非 web_search 名不得发出 web_search_call 事件: %v", e)
		case "response.output_item.done":
			if e.Item != nil {
				require.NotEqual(t, "web_search_call", e.Item.Type)
			}
		}
	}
	require.Empty(t, state.Outputs)
}
