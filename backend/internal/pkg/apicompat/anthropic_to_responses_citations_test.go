//go:build unit

// FORK: C-M-13 citations 建模与流式配对测试：citations_delta 解析、流式/非流式
// url_citation 注解、web_search_tool_result 配对、孤儿结果与截断流冲刷。

package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// citations_delta 的实测 JSON 形态（与 gateway_tool_rewrite_stream_test.go 的
// tnCitationsEvent 夹具同源）：Unmarshal 进 AnthropicStreamEvent 后 Delta.Citation
// 必须非空且字段可解析。
func TestAnthropicStreamEvent_CitationsDeltaCitationUnmarshal(t *testing.T) {
	raw := `{"type":"content_block_delta","index":0,"delta":{"type":"citations_delta","citation":{"type":"web_search_result_location","cited_text":"x","url":"https://example.com","title":"t","encrypted_index":"e"}}}`
	var evt AnthropicStreamEvent
	require.NoError(t, json.Unmarshal([]byte(raw), &evt))
	require.Equal(t, "content_block_delta", evt.Type)
	require.NotNil(t, evt.Delta)
	require.Equal(t, "citations_delta", evt.Delta.Type)
	require.NotEmpty(t, evt.Delta.Citation, "Delta.Citation 未保留 citation 原文")

	var citation anthropicWebSearchCitation
	require.NoError(t, json.Unmarshal(evt.Delta.Citation, &citation))
	require.Equal(t, "web_search_result_location", citation.Type)
	require.Equal(t, "x", citation.CitedText)
	require.Equal(t, "https://example.com", citation.URL)
	require.Equal(t, "t", citation.Title)
}

// AnthropicDelta 两个序列化分支（默认 / StopSequencePresent 显式分支）都必须保留
// citation 字段，两分支输出一致。
func TestAnthropicDelta_MarshalCitationBothBranches(t *testing.T) {
	citation := json.RawMessage(`{"type":"web_search_result_location","url":"https://example.com"}`)
	for _, present := range []bool{false, true} {
		delta := AnthropicDelta{Type: "citations_delta", Citation: citation, StopSequencePresent: present}
		data, err := json.Marshal(delta)
		require.NoError(t, err)
		var m map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(data, &m))
		require.Contains(t, m, "citation", "StopSequencePresent=%v 分支丢失 citation: %s", present, data)
		require.JSONEq(t, string(citation), string(m["citation"]))
	}
	// 无 citation 时两分支都不得多出 citation 键（既有字节不变）。
	for _, present := range []bool{false, true} {
		delta := AnthropicDelta{Type: "text_delta", Text: "hi", StopSequencePresent: present}
		data, err := json.Marshal(delta)
		require.NoError(t, err)
		require.NotContains(t, string(data), "citation")
	}
}

// 流式：text_delta + citations_delta（cited_text 可在正文找到）→ 恰好一条
// response.output_text.annotation.added，偏移为 rune 偏移（中文正文证明不是字节偏移）；
// 终态 output 的 part 携带该注解。
func TestAnthropicToResponses_StreamCitationsDeltaAnnotation(t *testing.T) {
	state := NewAnthropicEventToResponsesState()
	var events []ResponsesStreamEvent
	feed := func(evt *AnthropicStreamEvent) {
		events = append(events, AnthropicEventToResponsesEvents(evt, state)...)
	}

	feed(&AnthropicStreamEvent{
		Type:    "message_start",
		Message: &AnthropicResponse{ID: "msg_cit", Model: "claude-sonnet-4-5"},
	})
	feed(&AnthropicStreamEvent{
		Type:         "content_block_start",
		ContentBlock: &AnthropicContentBlock{Type: "text"},
	})
	feed(&AnthropicStreamEvent{
		Type:  "content_block_delta",
		Delta: &AnthropicDelta{Type: "text_delta", Text: "你好世界 world"},
	})
	feed(&AnthropicStreamEvent{
		Type: "content_block_delta",
		Delta: &AnthropicDelta{Type: "citations_delta", Citation: json.RawMessage(
			`{"type":"web_search_result_location","cited_text":"world","url":"https://example.com/a","title":"Example"}`),
		},
	})
	feed(&AnthropicStreamEvent{Type: "message_stop"})

	var annotationEvents []ResponsesStreamEvent
	for _, e := range events {
		if e.Type == "response.output_text.annotation.added" {
			annotationEvents = append(annotationEvents, e)
		}
	}
	require.Len(t, annotationEvents, 1, "应恰好一条 annotation.added: %v", events)
	ann := annotationEvents[0].Annotation
	require.NotNil(t, ann)
	require.Equal(t, "url_citation", ann.Type)
	require.Equal(t, "https://example.com/a", ann.URL)
	require.Equal(t, "Example", ann.Title)
	// "你好世界 " 是 5 个 rune；字节偏移会是 13/18，rune 偏移才是 5/10。
	require.Equal(t, 5, ann.StartIndex)
	require.Equal(t, 10, ann.EndIndex)

	// 终态 output 的 message part 携带同一注解。
	var terminal *ResponsesStreamEvent
	for i := range events {
		if events[i].Type == "response.completed" {
			terminal = &events[i]
		}
	}
	require.NotNil(t, terminal, "缺少 response.completed")
	require.NotNil(t, terminal.Response)
	var found bool
	for _, item := range terminal.Response.Output {
		if item.Type != "message" {
			continue
		}
		for _, part := range item.Content {
			if part.Type != "output_text" {
				continue
			}
			require.Len(t, part.Annotations, 1)
			require.Equal(t, "url_citation", part.Annotations[0].Type)
			require.Equal(t, "https://example.com/a", part.Annotations[0].URL)
			require.Equal(t, 5, part.Annotations[0].StartIndex)
			require.Equal(t, 10, part.Annotations[0].EndIndex)
			found = true
		}
	}
	require.True(t, found, "终态 output 缺带注解的 output_text part")
}

// char_location（无 url 类型）跳过：无注解事件，流正常完成，文本不受影响。
func TestAnthropicToResponses_StreamCitationsDeltaCharLocationSkipped(t *testing.T) {
	state := NewAnthropicEventToResponsesState()
	var events []ResponsesStreamEvent
	feed := func(evt *AnthropicStreamEvent) {
		events = append(events, AnthropicEventToResponsesEvents(evt, state)...)
	}

	feed(&AnthropicStreamEvent{
		Type:    "message_start",
		Message: &AnthropicResponse{ID: "msg_char", Model: "claude-sonnet-4-5"},
	})
	feed(&AnthropicStreamEvent{
		Type:         "content_block_start",
		ContentBlock: &AnthropicContentBlock{Type: "text"},
	})
	feed(&AnthropicStreamEvent{
		Type:  "content_block_delta",
		Delta: &AnthropicDelta{Type: "text_delta", Text: "answer"},
	})
	feed(&AnthropicStreamEvent{
		Type: "content_block_delta",
		Delta: &AnthropicDelta{Type: "citations_delta", Citation: json.RawMessage(
			`{"type":"char_location","cited_text":"answer","start_char_index":0,"end_char_index":6}`),
		},
	})
	feed(&AnthropicStreamEvent{Type: "content_block_stop"})
	feed(&AnthropicStreamEvent{Type: "message_stop"})

	for _, e := range events {
		require.NotEqual(t, "response.output_text.annotation.added", e.Type, "char_location 不得产生注解事件: %v", e)
	}
	var completed bool
	for _, e := range events {
		if e.Type == "response.completed" {
			completed = true
		}
	}
	require.True(t, completed, "流应正常完成")
	require.Len(t, state.Outputs, 1)
	require.Equal(t, "answer", state.Outputs[0].Content[0].Text)
}

// citations 先于任何 text 到达：无注解事件、不 panic，流正常完成。
func TestAnthropicToResponses_StreamCitationsDeltaBeforeText(t *testing.T) {
	state := NewAnthropicEventToResponsesState()
	var events []ResponsesStreamEvent
	feed := func(evt *AnthropicStreamEvent) {
		events = append(events, AnthropicEventToResponsesEvents(evt, state)...)
	}

	feed(&AnthropicStreamEvent{
		Type:    "message_start",
		Message: &AnthropicResponse{ID: "msg_early", Model: "claude-sonnet-4-5"},
	})
	// 没有任何 text 块/正文时就来了引用：cited_text 无处定位，必须安静跳过。
	feed(&AnthropicStreamEvent{
		Type: "content_block_delta",
		Delta: &AnthropicDelta{Type: "citations_delta", Citation: json.RawMessage(
			`{"type":"web_search_result_location","cited_text":"x","url":"https://example.com"}`),
		},
	})
	// cited_text 为空同样跳过。
	feed(&AnthropicStreamEvent{
		Type: "content_block_delta",
		Delta: &AnthropicDelta{Type: "citations_delta", Citation: json.RawMessage(
			`{"type":"web_search_result_location","cited_text":"","url":"https://example.com"}`),
		},
	})
	feed(&AnthropicStreamEvent{Type: "message_stop"})

	for _, e := range events {
		require.NotEqual(t, "response.output_text.annotation.added", e.Type, "无正文时不得产生注解事件: %v", e)
	}
	var completed bool
	for _, e := range events {
		if e.Type == "response.completed" {
			completed = true
		}
	}
	require.True(t, completed)
}

// 非流式：带 citations 的 text 块 → 输出 part 的 Annotations 含 url/title/rune 偏移；
// char_location、空 url、正文定位不到的条目跳过。
func TestAnthropicToResponses_NonStreamTextCitationsAnnotations(t *testing.T) {
	resp := &AnthropicResponse{
		ID:    "msg_nc",
		Model: "claude-sonnet-4-5",
		Content: []AnthropicContentBlock{
			{
				Type: "text",
				Text: "Paris is the capital.",
				Citations: json.RawMessage(`[
					{"type":"web_search_result_location","cited_text":"capital","url":"https://example.com/paris","title":"Paris"},
					{"type":"char_location","cited_text":"Paris","start_char_index":0,"end_char_index":5},
					{"type":"web_search_result_location","cited_text":"not in text","url":"https://example.com/x"},
					{"type":"web_search_result_location","cited_text":"capital","url":"  "}
				]`),
			},
		},
		Usage: AnthropicUsage{InputTokens: 5, OutputTokens: 3},
	}
	out := AnthropicToResponsesResponse(resp)
	require.Len(t, out.Output, 1)
	require.Equal(t, "message", out.Output[0].Type)
	part := out.Output[0].Content[0]
	require.Equal(t, "output_text", part.Type)
	require.Len(t, part.Annotations, 1, "只应保留带 url 且可定位的 web_search_result_location")
	ann := part.Annotations[0]
	require.Equal(t, "url_citation", ann.Type)
	require.Equal(t, "https://example.com/paris", ann.URL)
	require.Equal(t, "Paris", ann.Title)
	require.Equal(t, 13, ann.StartIndex) // "Paris is the " 共 13 个 rune
	require.Equal(t, 20, ann.EndIndex)
}

// 无 citations / citations 全被跳过时，part 不得多出 annotations 键（omitempty）。
func TestAnthropicToResponses_NonStreamTextWithoutUsableCitations(t *testing.T) {
	resp := &AnthropicResponse{
		ID:    "msg_nc2",
		Model: "claude-sonnet-4-5",
		Content: []AnthropicContentBlock{
			{Type: "text", Text: "plain answer"},
			{
				Type:      "text",
				Text:      "doc answer",
				Citations: json.RawMessage(`[{"type":"char_location","cited_text":"doc","start_char_index":0,"end_char_index":3}]`),
			},
		},
		Usage: AnthropicUsage{InputTokens: 5, OutputTokens: 3},
	}
	out := AnthropicToResponsesResponse(resp)
	for _, item := range out.Output {
		for _, part := range item.Content {
			require.Empty(t, part.Annotations)
		}
	}
}

// 流式配对：server_tool_use + web_search_tool_result → 恰好一条 web_search_call
// output_item.done，Action.Sources 非空；终态 output 同样带 sources。
func TestAnthropicToResponses_StreamWebSearchResultPairing(t *testing.T) {
	state := NewAnthropicEventToResponsesState()
	var events []ResponsesStreamEvent
	feed := func(evt *AnthropicStreamEvent) {
		events = append(events, AnthropicEventToResponsesEvents(evt, state)...)
	}

	feed(&AnthropicStreamEvent{
		Type:    "message_start",
		Message: &AnthropicResponse{ID: "msg_pair", Model: "claude-sonnet-4-5"},
	})
	feed(&AnthropicStreamEvent{
		Type: "content_block_start",
		ContentBlock: &AnthropicContentBlock{
			Type:  "server_tool_use",
			ID:    "srvtoolu_01",
			Name:  "web_search",
			Input: json.RawMessage(`{"query":"weather"}`),
		},
	})
	feed(&AnthropicStreamEvent{Type: "content_block_stop"})
	resultIdx := len(events)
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

	// 生命周期事件必须全部出现在 result 到达之后（延迟发射）。
	var doneItems []*ResponsesOutput
	var lifecycleAfterResult bool
	sawLifecycleBeforeResult := false
	for i, e := range events {
		switch e.Type {
		case "response.web_search_call.in_progress", "response.web_search_call.searching", "response.web_search_call.completed":
			if i < resultIdx {
				sawLifecycleBeforeResult = true
			} else {
				lifecycleAfterResult = true
			}
		case "response.output_item.done":
			if e.Item != nil && e.Item.Type == "web_search_call" {
				doneItems = append(doneItems, e.Item)
			}
		}
	}
	require.False(t, sawLifecycleBeforeResult, "result 到达前不得发射生命周期事件")
	require.True(t, lifecycleAfterResult, "result 到达后缺少生命周期事件")
	require.Len(t, doneItems, 1, "应恰好一条 web_search_call output_item.done")
	require.NotNil(t, doneItems[0].Action)
	require.Equal(t, "search", doneItems[0].Action.Type)
	require.Equal(t, "weather", doneItems[0].Action.Query)
	require.NotEmpty(t, doneItems[0].Action.Sources, "配对后应带 sources")
	var sources []map[string]any
	require.NoError(t, json.Unmarshal(doneItems[0].Action.Sources, &sources))
	require.Len(t, sources, 1)
	require.Equal(t, "https://example.com", sources[0]["url"])

	// 终态 output 同样带 sources。
	var terminal *ResponsesStreamEvent
	for i := range events {
		if events[i].Type == "response.completed" {
			terminal = &events[i]
		}
	}
	require.NotNil(t, terminal)
	var found bool
	for _, item := range terminal.Response.Output {
		if item.Type == "web_search_call" {
			require.NotNil(t, item.Action)
			require.NotEmpty(t, item.Action.Sources, "终态 output 的 web_search_call 应带 sources")
			found = true
		}
	}
	require.True(t, found, "终态 output 缺 web_search_call")
}

// 孤儿结果：没有 server_tool_use 时 web_search_tool_result 忽略，无任何
// web_search_call 事件，流正常完成。
func TestAnthropicToResponses_StreamWebSearchResultOrphanIgnored(t *testing.T) {
	state := NewAnthropicEventToResponsesState()
	var events []ResponsesStreamEvent
	feed := func(evt *AnthropicStreamEvent) {
		events = append(events, AnthropicEventToResponsesEvents(evt, state)...)
	}

	feed(&AnthropicStreamEvent{
		Type:    "message_start",
		Message: &AnthropicResponse{ID: "msg_orphan", Model: "claude-sonnet-4-5"},
	})
	feed(&AnthropicStreamEvent{
		Type: "content_block_start",
		ContentBlock: &AnthropicContentBlock{
			Type:      "web_search_tool_result",
			ToolUseID: "srvtoolu_ghost",
			Content:   json.RawMessage(`[{"type":"web_search_result","url":"https://example.com"}]`),
		},
	})
	feed(&AnthropicStreamEvent{Type: "content_block_stop"})
	feed(&AnthropicStreamEvent{Type: "message_stop"})

	for _, e := range events {
		switch e.Type {
		case "response.web_search_call.in_progress", "response.web_search_call.searching", "response.web_search_call.completed":
			t.Fatalf("孤儿 result 不得发射 web_search_call 事件: %v", e)
		case "response.output_item.done":
			if e.Item != nil {
				require.NotEqual(t, "web_search_call", e.Item.Type)
			}
		}
	}
	require.Empty(t, state.Outputs)
}

// result content 是错误对象 → item 照常发出（截断/失败也有完整生命周期），sources 为空。
func TestAnthropicToResponses_StreamWebSearchResultErrorObject(t *testing.T) {
	state := NewAnthropicEventToResponsesState()
	var events []ResponsesStreamEvent
	feed := func(evt *AnthropicStreamEvent) {
		events = append(events, AnthropicEventToResponsesEvents(evt, state)...)
	}

	feed(&AnthropicStreamEvent{
		Type:    "message_start",
		Message: &AnthropicResponse{ID: "msg_wserr", Model: "claude-sonnet-4-5"},
	})
	feed(&AnthropicStreamEvent{
		Type: "content_block_start",
		ContentBlock: &AnthropicContentBlock{
			Type:  "server_tool_use",
			ID:    "srvtoolu_err",
			Name:  "web_search",
			Input: json.RawMessage(`{"query":"q"}`),
		},
	})
	feed(&AnthropicStreamEvent{Type: "content_block_stop"})
	feed(&AnthropicStreamEvent{
		Type: "content_block_start",
		ContentBlock: &AnthropicContentBlock{
			Type:      "web_search_tool_result",
			ToolUseID: "srvtoolu_err",
			Content:   json.RawMessage(`{"type":"web_search_tool_result_error","error_code":"max_uses"}`),
		},
	})
	feed(&AnthropicStreamEvent{Type: "content_block_stop"})
	feed(&AnthropicStreamEvent{Type: "message_stop"})

	var done *ResponsesOutput
	sawLifecycle := false
	for _, e := range events {
		switch e.Type {
		case "response.web_search_call.in_progress", "response.web_search_call.searching", "response.web_search_call.completed":
			sawLifecycle = true
		case "response.output_item.done":
			if e.Item != nil && e.Item.Type == "web_search_call" {
				done = e.Item
			}
		}
	}
	require.True(t, sawLifecycle, "错误对象 result 也应发出完整生命周期")
	require.NotNil(t, done)
	require.NotNil(t, done.Action)
	require.Equal(t, "q", done.Action.Query)
	require.Empty(t, done.Action.Sources, "错误对象不得产生 sources")
}

// 截断流：有 server_tool_use 无 result——message_stop 与 finalize 两条路径都必须
// 冲刷出完整 item（无 sources）。
func TestAnthropicToResponses_StreamWebSearchPendingFlush(t *testing.T) {
	t.Run("message_stop flush", func(t *testing.T) {
		state := NewAnthropicEventToResponsesState()
		var events []ResponsesStreamEvent
		feed := func(evt *AnthropicStreamEvent) {
			events = append(events, AnthropicEventToResponsesEvents(evt, state)...)
		}
		feed(&AnthropicStreamEvent{
			Type:    "message_start",
			Message: &AnthropicResponse{ID: "msg_flush1", Model: "claude-sonnet-4-5"},
		})
		feed(&AnthropicStreamEvent{
			Type: "content_block_start",
			ContentBlock: &AnthropicContentBlock{
				Type:  "server_tool_use",
				ID:    "srvtoolu_f1",
				Name:  "web_search",
				Input: json.RawMessage(`{"query":"truncated"}`),
			},
		})
		feed(&AnthropicStreamEvent{Type: "content_block_stop"})
		feed(&AnthropicStreamEvent{Type: "message_stop"})

		var done *ResponsesOutput
		for _, e := range events {
			if e.Type == "response.output_item.done" && e.Item != nil && e.Item.Type == "web_search_call" {
				done = e.Item
			}
		}
		require.NotNil(t, done, "message_stop 应冲刷出完整 web_search_call 项")
		require.NotNil(t, done.Action)
		require.Equal(t, "truncated", done.Action.Query)
		require.Empty(t, done.Action.Sources, "冲刷项无 sources")
		require.Empty(t, state.pendingWebSearchCalls)
	})

	t.Run("finalize flush", func(t *testing.T) {
		state := NewAnthropicEventToResponsesState()
		var events []ResponsesStreamEvent
		feed := func(evt *AnthropicStreamEvent) {
			events = append(events, AnthropicEventToResponsesEvents(evt, state)...)
		}
		feed(&AnthropicStreamEvent{
			Type:    "message_start",
			Message: &AnthropicResponse{ID: "msg_flush2", Model: "claude-sonnet-4-5"},
		})
		feed(&AnthropicStreamEvent{
			Type: "content_block_start",
			ContentBlock: &AnthropicContentBlock{
				Type:  "server_tool_use",
				ID:    "srvtoolu_f2",
				Name:  "web_search",
				Input: json.RawMessage(`{"query":"abrupt"}`),
			},
		})
		// 没有 content_block_stop / message_stop，直接 finalize。
		finalEvents := FinalizeAnthropicResponsesStream(state)
		events = append(events, finalEvents...)

		var done *ResponsesOutput
		var completed bool
		for _, e := range events {
			switch e.Type {
			case "response.output_item.done":
				if e.Item != nil && e.Item.Type == "web_search_call" {
					done = e.Item
				}
			case "response.completed":
				completed = true
				require.NotNil(t, e.Response)
				var found bool
				for _, item := range e.Response.Output {
					if item.Type == "web_search_call" {
						require.NotNil(t, item.Action)
						require.Equal(t, "abrupt", item.Action.Query)
						found = true
					}
				}
				require.True(t, found, "终态 output 应含冲刷出的 web_search_call")
			}
		}
		require.True(t, completed)
		require.NotNil(t, done, "finalize 应冲刷出完整 web_search_call 项")
		require.NotNil(t, done.Action)
		require.Equal(t, "abrupt", done.Action.Query)
		require.Empty(t, done.Action.Sources)
		require.Empty(t, state.pendingWebSearchCalls)
	})
}

// 批量顺序 tool1、tool2、result1、result2 → 两个 item 各带自己的 sources，
// tool_use_id 配对不串位。
func TestAnthropicToResponses_StreamWebSearchResultBatchOrder(t *testing.T) {
	state := NewAnthropicEventToResponsesState()
	var events []ResponsesStreamEvent
	feed := func(evt *AnthropicStreamEvent) {
		events = append(events, AnthropicEventToResponsesEvents(evt, state)...)
	}

	feed(&AnthropicStreamEvent{
		Type:    "message_start",
		Message: &AnthropicResponse{ID: "msg_batch", Model: "claude-sonnet-4-5"},
	})
	for _, srv := range []struct{ id, query string }{
		{"srvtoolu_b1", "query-one"},
		{"srvtoolu_b2", "query-two"},
	} {
		feed(&AnthropicStreamEvent{
			Type: "content_block_start",
			ContentBlock: &AnthropicContentBlock{
				Type:  "server_tool_use",
				ID:    srv.id,
				Name:  "web_search",
				Input: json.RawMessage(`{"query":"` + srv.query + `"}`),
			},
		})
		feed(&AnthropicStreamEvent{Type: "content_block_stop"})
	}
	for _, res := range []struct{ toolUseID, url string }{
		{"srvtoolu_b1", "https://one.example"},
		{"srvtoolu_b2", "https://two.example"},
	} {
		feed(&AnthropicStreamEvent{
			Type: "content_block_start",
			ContentBlock: &AnthropicContentBlock{
				Type:      "web_search_tool_result",
				ToolUseID: res.toolUseID,
				Content:   json.RawMessage(`[{"type":"web_search_result","url":"` + res.url + `"}]`),
			},
		})
		feed(&AnthropicStreamEvent{Type: "content_block_stop"})
	}
	feed(&AnthropicStreamEvent{Type: "message_stop"})

	var doneItems []*ResponsesOutput
	for _, e := range events {
		if e.Type == "response.output_item.done" && e.Item != nil && e.Item.Type == "web_search_call" {
			doneItems = append(doneItems, e.Item)
		}
	}
	require.Len(t, doneItems, 2, "批量两次调用应发出两个 web_search_call 项")
	require.Equal(t, "ws_legacy_srvtoolu_b1", doneItems[0].ID)
	require.Equal(t, "query-one", doneItems[0].Action.Query)
	var s1 []map[string]any
	require.NoError(t, json.Unmarshal(doneItems[0].Action.Sources, &s1))
	require.Len(t, s1, 1)
	require.Equal(t, "https://one.example", s1[0]["url"])

	require.Equal(t, "ws_legacy_srvtoolu_b2", doneItems[1].ID)
	require.Equal(t, "query-two", doneItems[1].Action.Query)
	var s2 []map[string]any
	require.NoError(t, json.Unmarshal(doneItems[1].Action.Sources, &s2))
	require.Len(t, s2, 1)
	require.Equal(t, "https://two.example", s2[0]["url"])
	require.Empty(t, state.pendingWebSearchCalls)
}

// 低危 B 行为锁定：ToolUseID 为空 + 有 pending → 回退取最近一个 pending 并挂 sources
// （两个 pending 在场，配到的必须是后到的那个；先到的留在 pending 里等冲刷）。
func TestAnthropicToResponses_StreamWebSearchResultEmptyToolUseIDTakesLatestPending(t *testing.T) {
	state := NewAnthropicEventToResponsesState()
	var events []ResponsesStreamEvent
	feed := func(evt *AnthropicStreamEvent) {
		events = append(events, AnthropicEventToResponsesEvents(evt, state)...)
	}

	feed(&AnthropicStreamEvent{
		Type:    "message_start",
		Message: &AnthropicResponse{ID: "msg_emptytid", Model: "claude-sonnet-4-5"},
	})
	for _, srv := range []struct{ id, query string }{
		{"srvtoolu_e1", "query-first"},
		{"srvtoolu_e2", "query-second"},
	} {
		feed(&AnthropicStreamEvent{
			Type: "content_block_start",
			ContentBlock: &AnthropicContentBlock{
				Type:  "server_tool_use",
				ID:    srv.id,
				Name:  "web_search",
				Input: json.RawMessage(`{"query":"` + srv.query + `"}`),
			},
		})
		feed(&AnthropicStreamEvent{Type: "content_block_stop"})
	}
	// ToolUseID 为空：不走 id 匹配，直接回退最近 pending（query-second）。
	feed(&AnthropicStreamEvent{
		Type: "content_block_start",
		ContentBlock: &AnthropicContentBlock{
			Type:      "web_search_tool_result",
			ToolUseID: "",
			Content:   json.RawMessage(`[{"type":"web_search_result","url":"https://latest.example"}]`),
		},
	})
	feed(&AnthropicStreamEvent{Type: "content_block_stop"})
	feed(&AnthropicStreamEvent{Type: "message_stop"})

	var doneItems []*ResponsesOutput
	for _, e := range events {
		if e.Type == "response.output_item.done" && e.Item != nil && e.Item.Type == "web_search_call" {
			doneItems = append(doneItems, e.Item)
		}
	}
	require.Len(t, doneItems, 2, "配对项 + 冲刷项共两个 web_search_call")
	// 第一个发出的是被空 ToolUseID 配走的最近 pending。
	require.Equal(t, "query-second", doneItems[0].Action.Query)
	require.NotEmpty(t, doneItems[0].Action.Sources, "取最近 pending 后应挂 sources")
	var s0 []map[string]any
	require.NoError(t, json.Unmarshal(doneItems[0].Action.Sources, &s0))
	require.Len(t, s0, 1)
	require.Equal(t, "https://latest.example", s0[0]["url"])
	// 剩下的先到的 pending 由 message_stop 冲刷，无 sources。
	require.Equal(t, "query-first", doneItems[1].Action.Query)
	require.Empty(t, doneItems[1].Action.Sources)
	require.Empty(t, state.pendingWebSearchCalls)
}

// 低危 B 行为锁定：ToolUseID 非空但未匹配任何 pending（中继改写了 id）+ 有 pending →
// 回退取最近一个 pending 并挂 sources，调用本身不丢。
func TestAnthropicToResponses_StreamWebSearchResultUnmatchedToolUseIDTakesLatestPending(t *testing.T) {
	state := NewAnthropicEventToResponsesState()
	var events []ResponsesStreamEvent
	feed := func(evt *AnthropicStreamEvent) {
		events = append(events, AnthropicEventToResponsesEvents(evt, state)...)
	}

	feed(&AnthropicStreamEvent{
		Type:    "message_start",
		Message: &AnthropicResponse{ID: "msg_unmatched", Model: "claude-sonnet-4-5"},
	})
	feed(&AnthropicStreamEvent{
		Type: "content_block_start",
		ContentBlock: &AnthropicContentBlock{
			Type:  "server_tool_use",
			ID:    "srvtoolu_real",
			Name:  "web_search",
			Input: json.RawMessage(`{"query":"real-query"}`),
		},
	})
	feed(&AnthropicStreamEvent{Type: "content_block_stop"})
	// 非空但匹配不上：回退救回唯一的 pending。
	feed(&AnthropicStreamEvent{
		Type: "content_block_start",
		ContentBlock: &AnthropicContentBlock{
			Type:      "web_search_tool_result",
			ToolUseID: "srvtoolu_relay_rewritten",
			Content:   json.RawMessage(`[{"type":"web_search_result","url":"https://rescued.example"}]`),
		},
	})
	feed(&AnthropicStreamEvent{Type: "content_block_stop"})
	feed(&AnthropicStreamEvent{Type: "message_stop"})

	var doneItems []*ResponsesOutput
	for _, e := range events {
		if e.Type == "response.output_item.done" && e.Item != nil && e.Item.Type == "web_search_call" {
			doneItems = append(doneItems, e.Item)
		}
	}
	require.Len(t, doneItems, 1, "未匹配回退只救回一个调用")
	require.Equal(t, "ws_legacy_srvtoolu_real", doneItems[0].ID)
	require.Equal(t, "real-query", doneItems[0].Action.Query)
	require.NotEmpty(t, doneItems[0].Action.Sources, "未匹配回退后应挂 sources")
	var s []map[string]any
	require.NoError(t, json.Unmarshal(doneItems[0].Action.Sources, &s))
	require.Len(t, s, 1)
	require.Equal(t, "https://rescued.example", s[0]["url"])
	require.Empty(t, state.pendingWebSearchCalls)
}

// 低危 B 行为锁定：空 ToolUseID + 无 pending → 忽略，不产生任何 web_search_call 事件
// （非空 id 的孤儿场景见 StreamWebSearchResultOrphanIgnored）。
func TestAnthropicToResponses_StreamWebSearchResultEmptyToolUseIDOrphanIgnored(t *testing.T) {
	state := NewAnthropicEventToResponsesState()
	var events []ResponsesStreamEvent
	feed := func(evt *AnthropicStreamEvent) {
		events = append(events, AnthropicEventToResponsesEvents(evt, state)...)
	}

	feed(&AnthropicStreamEvent{
		Type:    "message_start",
		Message: &AnthropicResponse{ID: "msg_emptyorphan", Model: "claude-sonnet-4-5"},
	})
	feed(&AnthropicStreamEvent{
		Type: "content_block_start",
		ContentBlock: &AnthropicContentBlock{
			Type:      "web_search_tool_result",
			ToolUseID: "",
			Content:   json.RawMessage(`[{"type":"web_search_result","url":"https://ghost.example"}]`),
		},
	})
	feed(&AnthropicStreamEvent{Type: "content_block_stop"})
	feed(&AnthropicStreamEvent{Type: "message_stop"})

	for _, e := range events {
		switch e.Type {
		case "response.web_search_call.in_progress", "response.web_search_call.searching", "response.web_search_call.completed":
			t.Fatalf("空 ToolUseID 且无 pending 时不得发射 web_search_call 事件: %v", e)
		case "response.output_item.done":
			if e.Item != nil {
				require.NotEqual(t, "web_search_call", e.Item.Type)
			}
		}
	}
	require.Empty(t, state.Outputs)
}

// 低危 B 行为锁定：同一调用连发两个 result → 第一个按 id 消耗 pending 并发出带 sources 的
// 完整生命周期；第二个已无可配对的 pending（回退也无目标），按现状忽略，不产生第二项。
func TestAnthropicToResponses_StreamWebSearchResultDuplicateForSameCall(t *testing.T) {
	state := NewAnthropicEventToResponsesState()
	var events []ResponsesStreamEvent
	feed := func(evt *AnthropicStreamEvent) {
		events = append(events, AnthropicEventToResponsesEvents(evt, state)...)
	}

	feed(&AnthropicStreamEvent{
		Type:    "message_start",
		Message: &AnthropicResponse{ID: "msg_dup", Model: "claude-sonnet-4-5"},
	})
	feed(&AnthropicStreamEvent{
		Type: "content_block_start",
		ContentBlock: &AnthropicContentBlock{
			Type:  "server_tool_use",
			ID:    "srvtoolu_dup",
			Name:  "web_search",
			Input: json.RawMessage(`{"query":"dup-query"}`),
		},
	})
	feed(&AnthropicStreamEvent{Type: "content_block_stop"})
	for _, url := range []string{"https://first.example", "https://second.example"} {
		feed(&AnthropicStreamEvent{
			Type: "content_block_start",
			ContentBlock: &AnthropicContentBlock{
				Type:      "web_search_tool_result",
				ToolUseID: "srvtoolu_dup",
				Content:   json.RawMessage(`[{"type":"web_search_result","url":"` + url + `"}]`),
			},
		})
		feed(&AnthropicStreamEvent{Type: "content_block_stop"})
	}
	feed(&AnthropicStreamEvent{Type: "message_stop"})

	var doneItems []*ResponsesOutput
	for _, e := range events {
		if e.Type == "response.output_item.done" && e.Item != nil && e.Item.Type == "web_search_call" {
			doneItems = append(doneItems, e.Item)
		}
	}
	require.Len(t, doneItems, 1, "第二个 result 无 pending 可配，应被忽略")
	require.Equal(t, "ws_legacy_srvtoolu_dup", doneItems[0].ID)
	require.NotEmpty(t, doneItems[0].Action.Sources)
	var s []map[string]any
	require.NoError(t, json.Unmarshal(doneItems[0].Action.Sources, &s))
	require.Len(t, s, 1)
	require.Equal(t, "https://first.example", s[0]["url"], "应保留第一个 result 的 sources")
	require.Empty(t, state.pendingWebSearchCalls)
}

// 低危 A 回归锁定：连续两个空 ID 的 server_tool_use 块（中间无 result，message_stop 冲刷）
// → 两个 web_search_call 项的 ID 必须不同。回退 index 取 OutputIndex + 压入前 pending 长度；
// 若只用 OutputIndex，pending 期间它不递增，两块会拿到同一个 ws_legacy_index_N。
func TestAnthropicToResponses_StreamServerToolUseEmptyIDFallbackUnique(t *testing.T) {
	state := NewAnthropicEventToResponsesState()
	var events []ResponsesStreamEvent
	feed := func(evt *AnthropicStreamEvent) {
		events = append(events, AnthropicEventToResponsesEvents(evt, state)...)
	}

	feed(&AnthropicStreamEvent{
		Type:    "message_start",
		Message: &AnthropicResponse{ID: "msg_emptyid", Model: "claude-sonnet-4-5"},
	})
	for _, query := range []string{"empty-one", "empty-two"} {
		feed(&AnthropicStreamEvent{
			Type: "content_block_start",
			ContentBlock: &AnthropicContentBlock{
				Type:  "server_tool_use",
				ID:    "",
				Name:  "web_search",
				Input: json.RawMessage(`{"query":"` + query + `"}`),
			},
		})
		feed(&AnthropicStreamEvent{Type: "content_block_stop"})
	}
	feed(&AnthropicStreamEvent{Type: "message_stop"})

	var doneItems []*ResponsesOutput
	for _, e := range events {
		if e.Type == "response.output_item.done" && e.Item != nil && e.Item.Type == "web_search_call" {
			doneItems = append(doneItems, e.Item)
		}
	}
	require.Len(t, doneItems, 2, "两个空 ID 块冲刷后应有两个 web_search_call 项")
	require.NotEmpty(t, doneItems[0].ID)
	require.NotEmpty(t, doneItems[1].ID)
	require.NotEqual(t, doneItems[0].ID, doneItems[1].ID, "连续空 ID 块的回退 ID 不得重复")
	require.Equal(t, "empty-one", doneItems[0].Action.Query)
	require.Equal(t, "empty-two", doneItems[1].Action.Query)
	require.Empty(t, doneItems[0].Action.Sources)
	require.Empty(t, doneItems[1].Action.Sources)
	require.Empty(t, state.pendingWebSearchCalls)
}
