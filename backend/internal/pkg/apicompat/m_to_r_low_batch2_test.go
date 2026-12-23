//go:build unit

// FORK: M→R 方向低危项第 2 批锁定用例（MR-02 守卫滞留与 done/终止恢复对账、N1 done 类
// 关块点释放守卫、N2 边界释放不污染 done 对账、N3 连续 message 项守卫重置、
// MR-01 场景 (b) 未闭合标签→工具→普通正文、MR-03 残留签名不继承、MR-04 空名工具过滤、
// MR-05 message_start id 非空）。

package apicompat

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func mtrCollectThinking(events []AnthropicStreamEvent) string {
	var b strings.Builder
	for _, evt := range events {
		if evt.Type == "content_block_delta" && evt.Delta != nil && evt.Delta.Type == "thinking_delta" {
			_, _ = b.WriteString(evt.Delta.Thinking)
		}
	}
	return b.String()
}

// ---------------------------------------------------------------------------
// MR-02：标签守卫 pending 缓冲与 done/终止文本恢复交叉。
// 流式只喂出半个标签（守卫扣住未决），done/终止载荷带出完整载荷时：
// 滞留片段必须被载荷覆盖重新路由——不得与载荷拼接出标签垃圾（泄露），
// 不得被重复发出（重复），也不得丢失载荷内容。
// ---------------------------------------------------------------------------

func TestMToR_HeldTagFragmentReconciledByDonePayload(t *testing.T) {
	state := NewResponsesEventToAnthropicState()
	state.Model = "claude-opus-4-6"

	var events []AnthropicStreamEvent
	for _, evt := range []*ResponsesStreamEvent{
		{Type: "response.output_text.delta", OutputIndex: 0, ContentIndex: 0, Delta: "<thi"},
		{Type: "response.output_text.done", OutputIndex: 0, ContentIndex: 0, Text: "<thinking>secret</thinking>answer"},
		{Type: "response.completed", Response: &ResponsesResponse{ID: "resp_mr02_done", Status: "completed"}},
	} {
		events = append(events, ResponsesEventToAnthropicEvents(evt, state)...)
	}

	visible := collectAnthropicText(events)
	require.NotContains(t, visible, "<thinking>", "思考标签不得进入可见正文")
	require.NotContains(t, visible, "secret", "思考内容不得进入可见正文")
	require.NotContains(t, visible, "<thi", "半个标签片段不得单独泄露进可见正文")
	require.Equal(t, "answer", visible, "滞留片段被完整载荷覆盖后应只输出标签后的正文")
	require.Equal(t, "secret", mtrCollectThinking(events), "思考内容应改道进入 thinking 块且只出现一次")
	requireAnthropicBlockLifecycle(t, events)
	require.Equal(t, "message_stop", events[len(events)-1].Type)
}

func TestMToR_HeldTagFragmentReconciledByTerminalPayload(t *testing.T) {
	state := NewResponsesEventToAnthropicState()
	state.Model = "claude-opus-4-6"

	var events []AnthropicStreamEvent
	for _, evt := range []*ResponsesStreamEvent{
		{Type: "response.output_text.delta", OutputIndex: 0, ContentIndex: 0, Delta: "<thi"},
		{
			Type: "response.completed",
			Response: &ResponsesResponse{
				ID:     "resp_mr02_terminal",
				Status: "completed",
				Output: responsesMessageOutput("<thinking>secret</thinking>answer"),
			},
		},
	} {
		events = append(events, ResponsesEventToAnthropicEvents(evt, state)...)
	}

	visible := collectAnthropicText(events)
	require.NotContains(t, visible, "<thinking>", "思考标签不得进入可见正文")
	require.NotContains(t, visible, "<thi", "半个标签片段不得单独泄露进可见正文")
	require.Equal(t, "answer", visible)
	require.Equal(t, "secret", mtrCollectThinking(events))
	requireAnthropicBlockLifecycle(t, events)
	require.Equal(t, "message_stop", events[len(events)-1].Type)
}

// 载荷与滞留片段不一致时：片段按边界语义释放（不丢失），后续新文本块的
// 行首标签仍要能改道（done 关块点已释放守卫并重置回 Deciding）。
func TestMToR_HeldTagFragmentReleasedWhenDoneDiverges(t *testing.T) {
	state := NewResponsesEventToAnthropicState()
	state.Model = "claude-opus-4-6"

	var events []AnthropicStreamEvent
	for _, evt := range []*ResponsesStreamEvent{
		{Type: "response.output_text.delta", OutputIndex: 0, ContentIndex: 0, Delta: "<thi"},
		{Type: "response.output_text.done", OutputIndex: 0, ContentIndex: 0, Text: "Goodbye"},
		{Type: "response.output_text.delta", OutputIndex: 0, ContentIndex: 1, Delta: "<thinking>x</thinking>tail"},
		{Type: "response.completed", Response: &ResponsesResponse{ID: "resp_mr02_diverge", Status: "completed"}},
	} {
		events = append(events, ResponsesEventToAnthropicEvents(evt, state)...)
	}

	visible := collectAnthropicText(events)
	require.Contains(t, visible, "Goodbye", "分歧载荷不得丢失")
	require.Contains(t, visible, "tail", "后续正文应输出")
	require.NotContains(t, visible, "<thinking>", "后续行首标签仍须改道，不得泄露进可见正文")
	require.Contains(t, mtrCollectThinking(events), "x", "后续行首标签内容应改道进入 thinking 块")
	requireAnthropicBlockLifecycle(t, events)
}

// ---------------------------------------------------------------------------
// N1：done 类关块点（output_text.done / refusal.done / output_item.done /
// web_search、tool_search done / completed）关块前先释放守卫滞留缓冲。
// 这里锁定 completed 收尾：流里只有半个标签、终止载荷又无 message 时，
// 滞留片段必须在消息结束前释放（Finalize 在 message_stop 后不再做事）。
// ---------------------------------------------------------------------------

func TestMToR_CompletedReleasesHeldGuardText(t *testing.T) {
	state := NewResponsesEventToAnthropicState()
	state.Model = "claude-opus-4-6"

	var events []AnthropicStreamEvent
	for _, evt := range []*ResponsesStreamEvent{
		{Type: "response.output_text.delta", OutputIndex: 0, ContentIndex: 0, Delta: "<thi"},
		{Type: "response.completed", Response: &ResponsesResponse{ID: "resp_n1_completed", Status: "completed"}},
	} {
		events = append(events, ResponsesEventToAnthropicEvents(evt, state)...)
	}

	require.Equal(t, "<thi", collectAnthropicText(events), "completed 前滞留的片段必须释放，不得丢失")
	requireAnthropicBlockLifecycle(t, events)
	require.Equal(t, "message_stop", events[len(events)-1].Type)
}

// output_item.done 关块点同样先释放滞留缓冲。
func TestMToR_OutputItemDoneReleasesHeldGuardText(t *testing.T) {
	state := NewResponsesEventToAnthropicState()
	state.Model = "claude-opus-4-6"

	var events []AnthropicStreamEvent
	for _, evt := range []*ResponsesStreamEvent{
		{Type: "response.output_text.delta", OutputIndex: 0, ContentIndex: 0, Delta: "<thi"},
		{
			Type:        "response.output_item.done",
			OutputIndex: 0,
			Item:        &ResponsesOutput{Type: "message", Role: "assistant"},
		},
		{Type: "response.completed", Response: &ResponsesResponse{ID: "resp_n1_item_done", Status: "completed"}},
	} {
		events = append(events, ResponsesEventToAnthropicEvents(evt, state)...)
	}

	require.Equal(t, "<thi", collectAnthropicText(events), "output_item.done 关块前滞留片段必须释放")
	requireAnthropicBlockLifecycle(t, events)
	require.Equal(t, "message_stop", events[len(events)-1].Type)
}

// ---------------------------------------------------------------------------
// N2：边界释放的片段不得记入 textByPart。记入任何 part（旧实现记到空 part {0,0}）
// 都会污染该 part 的 done 对账：交错场景下 done 恢复会从中段切片或吞掉本应恢复的
// 后缀。锁定：片段从 part {2,0} 滞留、在 output_item.done 边界释放后，part {0,0}
// 的 done 后缀恢复仍然正确。
// ---------------------------------------------------------------------------

func TestMToR_BoundaryReleaseDoesNotPollishDoneReconciliation(t *testing.T) {
	state := NewResponsesEventToAnthropicState()
	state.Model = "claude-opus-4-6"

	var events []AnthropicStreamEvent
	for _, evt := range []*ResponsesStreamEvent{
		{Type: "response.output_text.delta", OutputIndex: 2, ContentIndex: 0, Delta: "<thi"},
		{
			Type:        "response.output_item.done",
			OutputIndex: 2,
			Item:        &ResponsesOutput{Type: "message", Role: "assistant"},
		},
		{Type: "response.output_text.delta", OutputIndex: 0, ContentIndex: 0, Delta: "first"},
		{Type: "response.output_text.done", OutputIndex: 0, ContentIndex: 0, Text: "firstX"},
		{Type: "response.completed", Response: &ResponsesResponse{ID: "resp_n2_pollish", Status: "completed"}},
	} {
		events = append(events, ResponsesEventToAnthropicEvents(evt, state)...)
	}

	visible := collectAnthropicText(events)
	require.Contains(t, visible, "firstX", "边界释放不得污染其他 part 的 done 后缀恢复")
	require.Contains(t, visible, "first")
	requireAnthropicBlockLifecycle(t, events)
}

// ---------------------------------------------------------------------------
// N3：连续 message 型 item 是新的文本边界。首条 message 正文判 Inactive 后，
// 第二条 message 的行首思考标签仍要改道，不得泄露进可见正文。
// ---------------------------------------------------------------------------

func TestMToR_SecondMessageItemRearmsTagGuard(t *testing.T) {
	state := NewResponsesEventToAnthropicState()
	state.Model = "claude-opus-4-6"

	var events []AnthropicStreamEvent
	for _, evt := range []*ResponsesStreamEvent{
		{Type: "response.output_item.added", OutputIndex: 0, Item: &ResponsesOutput{Type: "message", Role: "assistant"}},
		{Type: "response.output_text.delta", OutputIndex: 0, ContentIndex: 0, Delta: "Hello"},
		{Type: "response.output_item.done", OutputIndex: 0, Item: &ResponsesOutput{Type: "message", Role: "assistant"}},
		{Type: "response.output_item.added", OutputIndex: 1, Item: &ResponsesOutput{Type: "message", Role: "assistant"}},
		{Type: "response.output_text.delta", OutputIndex: 1, ContentIndex: 0, Delta: "<thinking>x</thinking>bye"},
		{Type: "response.output_item.done", OutputIndex: 1, Item: &ResponsesOutput{Type: "message", Role: "assistant"}},
		{Type: "response.completed", Response: &ResponsesResponse{ID: "resp_n3_message", Status: "completed"}},
	} {
		events = append(events, ResponsesEventToAnthropicEvents(evt, state)...)
	}

	visible := collectAnthropicText(events)
	require.Contains(t, visible, "Hello")
	require.Contains(t, visible, "bye")
	require.NotContains(t, visible, "<thinking>", "第二条 message 的行首标签不得泄露进可见正文")
	require.Contains(t, mtrCollectThinking(events), "x", "第二条 message 的行首标签内容应改道进入 thinking 块")
	requireAnthropicBlockLifecycle(t, events)
}

// ---------------------------------------------------------------------------
// MR-01 场景 (b)：未闭合标签 → 工具 → 普通正文。未闭合标签的内容归 thinking，
// 工具调用边界收尾守卫，工具后的普通正文正常输出、标签不改道也不泄露。
// ---------------------------------------------------------------------------

func TestMToR_UnclosedTagThenToolThenPlainText(t *testing.T) {
	state := NewResponsesEventToAnthropicState()
	state.Model = "claude-opus-4-6"

	var events []AnthropicStreamEvent
	for _, evt := range []*ResponsesStreamEvent{
		{Type: "response.output_text.delta", OutputIndex: 0, ContentIndex: 0, Delta: "<thinking>unclosed thought"},
		{
			Type:        "response.output_item.added",
			OutputIndex: 1,
			Item:        &ResponsesOutput{Type: "function_call", CallID: "call_1", Name: "lookup"},
		},
		{Type: "response.output_text.delta", OutputIndex: 2, ContentIndex: 0, Delta: "plain answer"},
		{Type: "response.completed", Response: &ResponsesResponse{ID: "resp_mr01_b", Status: "completed"}},
	} {
		events = append(events, ResponsesEventToAnthropicEvents(evt, state)...)
	}

	visible := collectAnthropicText(events)
	require.Equal(t, "plain answer", visible, "工具后的普通正文应原样输出，标签不得泄露")
	require.Contains(t, mtrCollectThinking(events), "unclosed thought", "未闭合标签的内容应归入 thinking 块")
	requireAnthropicBlockLifecycle(t, events)
}

// ---------------------------------------------------------------------------
// MR-03：done-only 迟到 reasoning 的签名不得被后续标签改道新开的 thinking 块继承。
// 文本块打开时 reasoning item done 携带签名 → 签名挂起；文本块关闭（非 thinking
// 分支不清签名）后标签改道新开 thinking 块 → 必须清空残留签名，新块只按自身
// 正文决定是否补合成签名。
// ---------------------------------------------------------------------------

func TestMToR_LateReasoningSignatureNotInheritedByTagThinking(t *testing.T) {
	assertSyntheticOnly := func(t *testing.T, events []AnthropicStreamEvent) {
		t.Helper()
		sigs := mtrSignatureDeltas(events)
		require.Len(t, sigs, 1, "只允许标签改道 thinking 块补发一次签名")
		require.NotEqual(t, "sig-A", sigs[0].Delta.Signature, "迟到 reasoning 的残留签名不得挂到后续无关节点")
		require.Equal(t, responsesBridgeSyntheticThinkingSignature, sigs[0].Delta.Signature, "有正文无真签名时补合成签名")
	}

	t.Run("late done after text re-arms guard and clears residue", func(t *testing.T) {
		state := NewResponsesEventToAnthropicState()
		state.Model = "claude-opus-4-6"

		var events []AnthropicStreamEvent
		for _, evt := range []*ResponsesStreamEvent{
			{Type: "response.output_text.delta", OutputIndex: 0, ContentIndex: 0, Delta: "plain"},
			{
				Type:        "response.output_item.done",
				OutputIndex: 1,
				Item:        &ResponsesOutput{Type: "reasoning", ID: "rs_late", EncryptedContent: "sig-A"},
			},
			{Type: "response.output_text.delta", OutputIndex: 2, ContentIndex: 0, Delta: "<thinking>tagged</thinking>answer"},
			{Type: "response.completed", Response: &ResponsesResponse{ID: "resp_mr03_sig", Status: "completed"}},
		} {
			events = append(events, ResponsesEventToAnthropicEvents(evt, state)...)
		}

		assertSyntheticOnly(t, events)
		require.Equal(t, "plainanswer", collectAnthropicText(events))
		require.Contains(t, mtrCollectThinking(events), "tagged")
		requireAnthropicBlockLifecycle(t, events)
	})

	t.Run("fresh guard clears residual signature", func(t *testing.T) {
		state := NewResponsesEventToAnthropicState()
		state.Model = "claude-opus-4-6"

		var events []AnthropicStreamEvent
		for _, evt := range []*ResponsesStreamEvent{
			{
				Type:        "response.output_item.done",
				OutputIndex: 0,
				Item:        &ResponsesOutput{Type: "reasoning", ID: "rs_1", EncryptedContent: "sig-A"},
			},
			{Type: "response.output_text.delta", OutputIndex: 1, ContentIndex: 0, Delta: "<thinking>tagged</thinking>answer"},
			{Type: "response.completed", Response: &ResponsesResponse{ID: "resp_mr03_sig2", Status: "completed"}},
		} {
			events = append(events, ResponsesEventToAnthropicEvents(evt, state)...)
		}

		assertSyntheticOnly(t, events)
		require.Equal(t, "answer", collectAnthropicText(events))
		require.Contains(t, mtrCollectThinking(events), "tagged")
		requireAnthropicBlockLifecycle(t, events)
	})
}

// ---------------------------------------------------------------------------
// MR-04：请求侧空名工具过滤。名为空或纯空白的 function 工具不得进入 Responses
// 出站工具列表（避免上游 400）；正常工具不受影响。
// ---------------------------------------------------------------------------

func TestMToR_RequestEmptyNameToolFiltered(t *testing.T) {
	req := &AnthropicRequest{
		Model:     "gpt-5.5",
		MaxTokens: 128,
		Messages: []AnthropicMessage{
			{Role: "user", Content: json.RawMessage(`"run"`)},
		},
		Tools: []AnthropicTool{
			{Type: "function", Name: "", InputSchema: json.RawMessage(`{"type":"object"}`)},
			{Type: "function", Name: "   ", InputSchema: json.RawMessage(`{"type":"object"}`)},
			{Type: "function", Name: "lookup", InputSchema: json.RawMessage(`{"type":"object"}`)},
		},
	}

	out, err := AnthropicToResponses(req)
	require.NoError(t, err)
	require.Len(t, out.Tools, 1, "空名/纯空白名工具必须被过滤")
	require.Equal(t, "lookup", out.Tools[0].Name)
	require.Equal(t, "function", out.Tools[0].Type)
}

// ---------------------------------------------------------------------------
// MR-05：message_start 的 message.id 必须非空。上游省略 response.created、
// 或 created 携带空 ID 时，桥内合成 resp_ 前缀的非空 id。
// ---------------------------------------------------------------------------

func TestMToR_MessageStartIDAlwaysNonEmpty(t *testing.T) {
	t.Run("created with empty id", func(t *testing.T) {
		state := NewResponsesEventToAnthropicState()
		state.Model = "gpt-5.5"
		events := ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{
			Type:     "response.created",
			Response: &ResponsesResponse{ID: "", Model: "gpt-5.5"},
		}, state)
		require.Len(t, events, 1)
		require.Equal(t, "message_start", events[0].Type)
		require.NotNil(t, events[0].Message)
		require.NotEmpty(t, strings.TrimSpace(events[0].Message.ID), "message_start.message.id 不得为空")
		require.True(t, strings.HasPrefix(events[0].Message.ID, "resp_"), "合成 id 应与 Responses 侧同源: %q", events[0].Message.ID)
	})

	t.Run("no created at all", func(t *testing.T) {
		state := NewResponsesEventToAnthropicState()
		state.Model = "gpt-5.5"
		events := ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{
			Type:        "response.output_item.added",
			OutputIndex: 0,
			Item:        &ResponsesOutput{Type: "function_call", CallID: "call_1", Name: "lookup"},
		}, state)
		require.NotEmpty(t, events)
		require.Equal(t, "message_start", events[0].Type)
		require.NotNil(t, events[0].Message)
		require.NotEmpty(t, strings.TrimSpace(events[0].Message.ID))
		require.True(t, strings.HasPrefix(events[0].Message.ID, "resp_"))
	})

	t.Run("created with real id preserved", func(t *testing.T) {
		state := NewResponsesEventToAnthropicState()
		state.Model = "gpt-5.5"
		events := ResponsesEventToAnthropicEvents(&ResponsesStreamEvent{
			Type:     "response.created",
			Response: &ResponsesResponse{ID: "resp_real_123", Model: "gpt-5.5"},
		}, state)
		require.Len(t, events, 1)
		require.Equal(t, "resp_real_123", events[0].Message.ID)
	})
}
