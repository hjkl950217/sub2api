//go:build unit

// FORK: 原生 Anthropic 直通 SSE 帧边界、补签插入位置与多块补签回归用例（二开新增测试文件）。

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// 校验原生 Anthropic 直通补签时按完整 SSE 帧输出：每个事件的 event 名必须与
// data JSON 的 type 一致，合成 signature_delta 必须是独立完整帧并位于 stop 帧之前。
func TestRound5NativeSSEFrameBoundary(t *testing.T) {
	gin.SetMode(gin.TestMode)
	body := []byte(`{"model":"k3","max_tokens":32,"stream":true,` +
		`"thinking":{"type":"enabled","budget_tokens":1024},` +
		`"messages":[{"role":"user","content":"hi"}]}`)
	upstream := &httpUpstreamRecorder{resp: nativeAnthropicThinkingSigSSEBody(
		"event: content_block_start\n"+
			"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\n",
		"event: content_block_delta\n"+
			"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"hello\"}}\n",
		"event: content_block_stop\n"+
			"data: {\"type\":\"content_block_stop\",\"index\":0}\n",
	)}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	_, err := svc.ForwardAsAnthropic(context.Background(), c, nativeAnthropicTestAccount(), body, "", "")
	require.NoError(t, err)

	events := parseNativeAnthropicSSEOutEvents(t, recorder.Body.String())
	var kinds []string
	sigIndex, stopIndex := -1, -1
	for i, ev := range events {
		kinds = append(kinds, ev.typ)
		if ev.deltaType == "signature_delta" {
			sigIndex = i
		}
		if ev.typ == "content_block_stop" {
			stopIndex = i
		}
	}
	require.NotEqual(t, -1, stopIndex, "缺少 content_block_stop 帧")
	require.NotEqual(t, -1, sigIndex, "缺少 signature_delta 帧")
	require.Less(t, sigIndex, stopIndex, "signature_delta 必须在 content_block_stop 帧之前")
	require.Contains(t, recorder.Body.String(), `"signature":"`+nativeAnthropicSyntheticThinkingSignature+`"`)
	require.Equal(t, []string{
		"message_start",
		"content_block_start",
		"content_block_delta",
		"content_block_delta",
		"content_block_stop",
		"message_delta",
		"message_stop",
	}, kinds)
}

type nativeAnthropicSSEOutEvent struct {
	eventName string
	typ       string
	index     int
	deltaType string
	signature string
}

// parseNativeAnthropicSSEOutEvents 按 SSE 规范解析输出：以空行切分事件块，块内收集
// 所有 data: 行（去掉前缀后可选一个空格）并以 "\n" 拼接后再 json.Unmarshal；event 行
// 名必须与 data.type 一致。不再按 event: 行切分，避免把非法合并帧误判为合法事件。
func parseNativeAnthropicSSEOutEvents(t *testing.T, body string) []nativeAnthropicSSEOutEvent {
	t.Helper()
	normalized := strings.ReplaceAll(body, "\r\n", "\n")
	var events []nativeAnthropicSSEOutEvent
	for _, rawBlock := range strings.Split(normalized, "\n\n") {
		if strings.TrimSpace(rawBlock) == "" {
			continue
		}
		var eventName string
		var dataLines []string
		for _, line := range strings.Split(rawBlock, "\n") {
			switch {
			case line == "":
				continue
			case strings.HasPrefix(line, ":"):
				// 注释/心跳行。
				continue
			case strings.HasPrefix(line, "event:"):
				eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			case strings.HasPrefix(line, "data:"):
				payload := strings.TrimPrefix(line, "data:")
				payload = strings.TrimPrefix(payload, " ")
				dataLines = append(dataLines, payload)
			}
		}
		require.NotEmpty(t, eventName, "每个 SSE 事件块都必须有 event 行: %q", rawBlock)
		require.NotEmpty(t, dataLines, "每个 SSE 事件块都必须有 data 行: %q", rawBlock)
		payload := strings.Join(dataLines, "\n")
		var parsed struct {
			Type  string `json:"type"`
			Index int    `json:"index"`
			Delta struct {
				Type      string `json:"type"`
				Signature string `json:"signature"`
			} `json:"delta"`
		}
		require.NoError(t, json.Unmarshal([]byte(payload), &parsed), "payload=%q block=%q", payload, rawBlock)
		require.Equal(t, eventName, parsed.Type, "event 名必须与 data.type 一致: %q", payload)
		events = append(events, nativeAnthropicSSEOutEvent{
			eventName: eventName,
			typ:       parsed.Type,
			index:     parsed.Index,
			deltaType: parsed.Delta.Type,
			signature: parsed.Delta.Signature,
		})
	}
	return events
}

// requireSyntheticSignatureImmediatelyBeforeStop 断言每个 index 都在自己的
// content_block_stop 之前紧邻一条合成 signature_delta 事件。
func requireSyntheticSignatureImmediatelyBeforeStop(t *testing.T, events []nativeAnthropicSSEOutEvent, index int) {
	t.Helper()
	sigIdx, stopIdx := -1, -1
	for i, ev := range events {
		if ev.typ == "content_block_delta" && ev.deltaType == "signature_delta" &&
			ev.index == index && ev.signature == nativeAnthropicSyntheticThinkingSignature {
			sigIdx = i
		}
		if ev.typ == "content_block_stop" && ev.index == index {
			stopIdx = i
		}
	}
	require.NotEqual(t, -1, sigIdx, "index=%d 缺少补签 signature_delta", index)
	require.NotEqual(t, -1, stopIdx, "index=%d 缺少 content_block_stop", index)
	require.Equal(t, stopIdx-1, sigIdx, "补签 signature_delta 必须紧邻 index=%d 的 content_block_stop 之前", index)
}

func nativeAnthropicStreamRecorder(t *testing.T, resp *http.Response) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	body := []byte(`{"model":"k3","max_tokens":32,"stream":true,` +
		`"thinking":{"type":"enabled","budget_tokens":1024},` +
		`"messages":[{"role":"user","content":"hi"}]}`)
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: &httpUpstreamRecorder{resp: resp}}
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	_, err := svc.ForwardAsAnthropic(context.Background(), c, nativeAnthropicTestAccount(), body, "", "")
	require.NoError(t, err)
	return recorder
}

// FORK-ANCHOR: native-anthropic-thinking-signature-multi-slot-test（二开：状态机按块 index 独立）
// 两个无签名 thinking 块的事件交错或缺少 stop 时，状态机必须按块 index 独立判断，
// 不能把后一个块的状态盖到前一个块上，也不能把补签 index 报到错误的块。
func TestRound6NativeAnthropicThinkingSigGuardIndependentBlocks(t *testing.T) {
	needByIndex := map[int]bool{}
	var guard nativeAnthropicThinkingSigGuard
	payloads := []string{
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"first"}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"thinking_delta","thinking":"second"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_stop","index":1}`,
	}
	for _, payload := range payloads {
		if idx, need := guard.observeData(payload); need {
			needByIndex[idx] = true
		}
	}
	require.Equal(t, map[int]bool{0: true, 1: true}, needByIndex, "两个块必须各自在自己的 stop 上报补签 index")

	// 已 stop 的块再次收到 stop 不得重复补签；index 不匹配的 delta 不得污染其它块。
	require.False(t, func() bool {
		_, need := guard.observeData(`{"type":"content_block_stop","index":0}`)
		return need
	}(), "已关闭的块不应再次补签")
	var guard2 nativeAnthropicThinkingSigGuard
	for _, payload := range []string{
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"thinking_delta","thinking":"wrong-block"}}`,
		`{"type":"content_block_stop","index":0}`,
	} {
		_, need := guard2.observeData(payload)
		require.False(t, need, "index 不匹配的 delta 不应给 index 0 记账")
	}
}

// FORK-ANCHOR: native-anthropic-thinking-signature-multi-slot-test（二开：多个无签名 thinking 块各自补签）
// 两个无签名 thinking 块按标准空行分帧到达时，每个块都必须在自己的
// content_block_stop 之前收到同 index 的合成 signature_delta。
func TestRound6NativeSSEMultiThinkingBlocksInOneFrame(t *testing.T) {
	// 标准空行分帧：每个事件块之间以空行结束。
	frames := "event: content_block_start\n" +
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\n\n" +
		"event: content_block_delta\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"first\"}}\n\n" +
		"event: content_block_stop\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"event: content_block_start\n" +
		"data: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\n\n" +
		"event: content_block_delta\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"second\"}}\n\n" +
		"event: content_block_stop\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":1}\n"
	recorder := nativeAnthropicStreamRecorder(t, nativeAnthropicThinkingSigSSEBody(frames))
	events := parseNativeAnthropicSSEOutEvents(t, recorder.Body.String())

	stopSeen := map[int]bool{}
	sigSeen := map[int]bool{}
	for i, ev := range events {
		if ev.typ == "content_block_delta" && ev.deltaType == "signature_delta" && ev.signature == nativeAnthropicSyntheticThinkingSignature {
			sigSeen[ev.index] = true
			require.Less(t, i+1, len(events), "signature_delta(index=%d) 之后缺少 content_block_stop", ev.index)
			next := events[i+1]
			require.Equal(t, "content_block_stop", next.typ, "signature_delta(index=%d) 之后必须紧跟 content_block_stop，实际=%s", ev.index, next.typ)
			require.Equal(t, ev.index, next.index, "signature_delta 与 content_block_stop 的 index 必须一致")
		}
		if ev.typ == "content_block_stop" {
			stopSeen[ev.index] = true
			require.GreaterOrEqual(t, i, 1, "content_block_stop(index=%d) 之前缺少事件", ev.index)
			prev := events[i-1]
			require.Equal(t, "signature_delta", prev.deltaType, "content_block_stop(index=%d) 前必须紧邻 signature_delta，实际=%s/%s", ev.index, prev.typ, prev.deltaType)
			require.Equal(t, ev.index, prev.index, "补签 index 必须属于当前块")
		}
	}
	require.Equal(t, map[int]bool{0: true, 1: true}, stopSeen)
	require.Equal(t, map[int]bool{0: true, 1: true}, sigSeen, "两个 thinking 块必须各自收到自己的合成签名")
}

// FORK-ANCHOR: native-anthropic-thinking-signature-insert-pos-comment-test（二开：event 与 data 之间的注释行不拆散补签位置）
// 注释/心跳行夹在 event 行与 data 行之间时，补签帧仍必须落在该 stop 事件之前，
// 不能插进 event 行与 data 行之间把事件拆开。
func TestRound8NativeSSECommentLineBetweenEventAndData(t *testing.T) {
	frames := "event: content_block_start\n" +
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\n\n" +
		"event: content_block_delta\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"hi\"}}\n\n" +
		"event: content_block_stop\n" +
		": ping\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":0}\n"
	recorder := nativeAnthropicStreamRecorder(t, nativeAnthropicThinkingSigSSEBody(frames))

	events := parseNativeAnthropicSSEOutEvents(t, recorder.Body.String())
	requireSyntheticSignatureImmediatelyBeforeStop(t, events, 0)

	wantStopFrame := "event: content_block_stop\n" +
		": ping\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n"
	require.Contains(t, recorder.Body.String(), nativeAnthropicSyntheticSigSSE(0)+wantStopFrame,
		"注释行夹在 event 与 data 之间时补签帧必须仍在 stop 事件之前，且不得拆散事件块")
}

// FORK-ANCHOR: native-anthropic-thinking-signature-insert-pos-test（二开：data 先于 event 的连续同类型事件不串位）
// 标准空行分帧下，每个事件块内 data 行仍在 event 行之前；每个 content_block_stop
// 必须各自在自己的事件块之前收到同 index 的合成 signature_delta，且 data-before-event
// 顺序保持不变，不能把补签帧插进 data 与 event 之间。
func TestRound8NativeSSEDataBeforeEventConsecutiveStops(t *testing.T) {
	frames := "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\n" +
		"event: content_block_start\n\n" +
		"data: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\n" +
		"event: content_block_start\n\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"first\"}}\n" +
		"event: content_block_delta\n\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"second\"}}\n" +
		"event: content_block_delta\n\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":0}\n" +
		"event: content_block_stop\n\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":1}\n" +
		"event: content_block_stop\n"
	recorder := nativeAnthropicStreamRecorder(t, nativeAnthropicThinkingSigSSEBody(frames))
	body := recorder.Body.String()

	events := parseNativeAnthropicSSEOutEvents(t, body)
	requireSyntheticSignatureImmediatelyBeforeStop(t, events, 0)
	requireSyntheticSignatureImmediatelyBeforeStop(t, events, 1)

	// data 先于 event 的上游顺序必须保持，补签帧不得插入同一事件块的 data 与 event 之间。
	for _, wantPair := range []string{
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\nevent: content_block_start\n",
		"data: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\nevent: content_block_start\n",
		"data: {\"type\":\"content_block_stop\",\"index\":0}\nevent: content_block_stop\n",
		"data: {\"type\":\"content_block_stop\",\"index\":1}\nevent: content_block_stop\n",
	} {
		require.Contains(t, body, wantPair, "data-before-event 顺序必须保持")
	}
	require.Contains(t, body, "\n\n"+nativeAnthropicSyntheticSigSSE(0)+"data: {\"type\":\"content_block_stop\",\"index\":0}\n",
		"补签帧必须作为独立事件块出现在 stop 事件块之前")
}

// FORK-ANCHOR: native-anthropic-thinking-signature-insert-pos-event-first-test（二开：event 先于 data 的连续 stop 不串位）
// 标准空行分帧、event 先于 data 时，连续两个 stop 必须各自在自己的 event 行之前补签。
func TestRound8NativeSSEEventBeforeDataConsecutiveStops(t *testing.T) {
	frames := "event: content_block_start\n" +
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\n\n" +
		"event: content_block_start\n" +
		"data: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\n\n" +
		"event: content_block_delta\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"first\"}}\n\n" +
		"event: content_block_delta\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"second\"}}\n\n" +
		"event: content_block_stop\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"event: content_block_stop\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":1}\n"
	recorder := nativeAnthropicStreamRecorder(t, nativeAnthropicThinkingSigSSEBody(frames))
	body := recorder.Body.String()

	events := parseNativeAnthropicSSEOutEvents(t, body)
	requireSyntheticSignatureImmediatelyBeforeStop(t, events, 0)
	requireSyntheticSignatureImmediatelyBeforeStop(t, events, 1)
	require.Contains(t, body, "\n\n"+nativeAnthropicSyntheticSigSSE(0)+"event: content_block_stop\n",
		"event 先于 data 的连续 stop 必须在各自的 event 行之前补签")
	require.Contains(t, body, "\n\n"+nativeAnthropicSyntheticSigSSE(1)+"event: content_block_stop\n",
		"event 先于 data 的连续 stop 必须在各自的 event 行之前补签")
}

// FORK-ANCHOR: native-anthropic-thinking-signature-multi-slot-test（二开：start 携带思考正文无 delta 时也补签）
// 上游把整段思考放在 content_block_start、不发 thinking_delta 时，与非流式
// fillNativeAnthropicThinkingSignatures 对齐，仍需在 stop 前补签。
func TestRound7NativeSSEBackfillsStartBlockThinkingBody(t *testing.T) {
	recorder := nativeAnthropicStreamRecorder(t, nativeAnthropicThinkingSigSSEBody(
		"event: content_block_start\n"+
			"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"inline reasoning\",\"signature\":\"\"}}\n",
		"event: content_block_stop\n"+
			"data: {\"type\":\"content_block_stop\",\"index\":0}\n",
	))
	events := parseNativeAnthropicSSEOutEvents(t, recorder.Body.String())
	sigSeen, stopSeen := false, false
	for i, ev := range events {
		if ev.typ == "content_block_delta" && ev.deltaType == "signature_delta" && ev.index == 0 &&
			ev.signature == nativeAnthropicSyntheticThinkingSignature {
			sigSeen = true
			require.Less(t, i+1, len(events), "signature_delta 之后缺少 content_block_stop")
			require.Equal(t, "content_block_stop", events[i+1].typ)
			require.Equal(t, 0, events[i+1].index)
		}
		if ev.typ == "content_block_stop" && ev.index == 0 {
			stopSeen = true
		}
	}
	require.True(t, stopSeen, "缺少 index 0 的 content_block_stop")
	require.True(t, sigSeen, "start 块已携带思考正文时必须补合成签名")
}

// FORK-ANCHOR: native-anthropic-thinking-signature-multi-slot-test（二开：data 先于 event 的帧不拆散事件）
// 上游把 data 写在 event 之前时，补签帧不得插进同一事件块的 data 行与其 event 行之间，
// 必须作为独立事件整帧落在对应 content_block_stop 事件块之前。
func TestRound7NativeSSEDataBeforeEventOrderPreserved(t *testing.T) {
	frames := "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\n" +
		"event: content_block_start\n\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"first\"}}\n" +
		"event: content_block_delta\n\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":0}\n" +
		"event: content_block_stop\n\n" +
		"data: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\n" +
		"event: content_block_start\n\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"second\"}}\n" +
		"event: content_block_delta\n\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":1}\n" +
		"event: content_block_stop\n"
	recorder := nativeAnthropicStreamRecorder(t, nativeAnthropicThinkingSigSSEBody(frames))
	body := recorder.Body.String()

	events := parseNativeAnthropicSSEOutEvents(t, body)
	requireSyntheticSignatureImmediatelyBeforeStop(t, events, 0)
	requireSyntheticSignatureImmediatelyBeforeStop(t, events, 1)

	for _, wantPair := range []string{
		"data: {\"type\":\"content_block_stop\",\"index\":0}\nevent: content_block_stop\n",
		"data: {\"type\":\"content_block_stop\",\"index\":1}\nevent: content_block_stop\n",
	} {
		require.Contains(t, body, wantPair, "data 先于 event 的顺序必须保持，补签帧不得插进同一事件块")
	}
	require.Contains(t, body, "\n\n"+nativeAnthropicSyntheticSigSSE(0)+"data: {\"type\":\"content_block_stop\",\"index\":0}\n",
		"index 0 的补签帧必须作为独立事件块落在 stop 事件块之前")
	require.Contains(t, body, "\n\n"+nativeAnthropicSyntheticSigSSE(1)+"data: {\"type\":\"content_block_stop\",\"index\":1}\n",
		"index 1 的补签帧必须作为独立事件块落在 stop 事件块之前")
}

// FORK-ANCHOR: native-anthropic-synthetic-frame-boundary-test（二开：畸形无空行上游中，帧中间插入补签帧前必须补空行边界）
// 上游事件之间没有空行、整段直到最后一个事件之后才有空行时，补签帧会落在帧中间；
// 必须在合成帧之前补一个空行终止前一个事件，保证规范解析器不会把合成帧并入前一个事件。
func TestRound8NativeSSEMalformedFrameInsertsBoundaryBeforeSyntheticSignature(t *testing.T) {
	// 事件之间只有单换行，整段直到 stop 之后才出现空行，因此补签帧需要插进帧中间。
	oneFrame := "event: content_block_start\n" +
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\n" +
		"event: content_block_delta\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"hi\"}}\n" +
		"event: content_block_stop\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":0}\n"
	recorder := nativeAnthropicStreamRecorder(t, nativeAnthropicThinkingSigSSEBody(oneFrame))

	body := recorder.Body.String()
	sig := nativeAnthropicSyntheticSigSSE(0)
	require.Contains(t, body, "\n\n"+sig,
		"帧中间插入补签帧前必须写空行边界，否则合成帧会并入前一事件的 data: 行")
	require.Contains(t, body, sig+"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n",
		"补空行后合成帧必须是独立事件且其后紧跟原 stop 事件")

	blocks := strings.Split(body, "\n\n")
	foundSynthetic := false
	for i, block := range blocks {
		if block == strings.TrimSuffix(sig, "\n\n") {
			foundSynthetic = true
			require.Less(t, i+1, len(blocks), "合成帧之后缺少 stop 事件块")
			require.Equal(t, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}",
				blocks[i+1], "合成帧的下一个完整事件块必须是 content_block_stop")
		}
	}
	require.True(t, foundSynthetic, "输出中必须存在独立的合成 signature_delta 事件块: %q", body)
}

// FORK-ANCHOR: native-anthropic-thinking-signature-multi-slot-test（二开：标准分帧多块混合不回归）
// 标准空行分帧下：无签名块补签、已有真签名块保留、redacted_thinking 不补签，各自互不影响。
func TestRound6NativeSSEMixedThinkingBlocksStandardFrames(t *testing.T) {
	recorder := nativeAnthropicStreamRecorder(t, nativeAnthropicThinkingSigSSEBody(
		"event: content_block_start\n"+
			"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\n",
		"event: content_block_delta\n"+
			"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"unsigned\"}}\n",
		"event: content_block_stop\n"+
			"data: {\"type\":\"content_block_stop\",\"index\":0}\n",
		"event: content_block_start\n"+
			"data: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"real-sig\"}}\n",
		"event: content_block_delta\n"+
			"data: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"signed\"}}\n",
		"event: content_block_stop\n"+
			"data: {\"type\":\"content_block_stop\",\"index\":1}\n",
		"event: content_block_start\n"+
			"data: {\"type\":\"content_block_start\",\"index\":2,\"content_block\":{\"type\":\"redacted_thinking\",\"data\":\"xxx\"}}\n",
		"event: content_block_stop\n"+
			"data: {\"type\":\"content_block_stop\",\"index\":2}\n",
		"event: content_block_start\n"+
			"data: {\"type\":\"content_block_start\",\"index\":3,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\n",
		"event: content_block_delta\n"+
			"data: {\"type\":\"content_block_delta\",\"index\":3,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"unsigned2\"}}\n",
		"event: content_block_stop\n"+
			"data: {\"type\":\"content_block_stop\",\"index\":3}\n",
	))
	events := parseNativeAnthropicSSEOutEvents(t, recorder.Body.String())

	signatureByIndex := map[int]string{}
	for _, ev := range events {
		if ev.typ == "content_block_delta" && ev.deltaType == "signature_delta" {
			signatureByIndex[ev.index] = ev.signature
		}
	}
	require.Equal(t, map[int]string{
		0: nativeAnthropicSyntheticThinkingSignature,
		3: nativeAnthropicSyntheticThinkingSignature,
	}, signatureByIndex, "只有无签名 thinking 块（index 0/3）补签，redacted_thinking 不应补签")
	require.Contains(t, recorder.Body.String(), `"signature":"real-sig"`, "真签名必须保持原值")

	for i, ev := range events {
		if ev.typ != "content_block_stop" {
			continue
		}
		prev := events[i-1]
		switch ev.index {
		case 0, 3:
			require.Equal(t, "signature_delta", prev.deltaType, "content_block_stop(index=%d) 前必须紧邻 signature_delta", ev.index)
			require.Equal(t, ev.index, prev.index)
		default:
			require.NotEqual(t, "signature_delta", prev.deltaType, "content_block_stop(index=%d) 不应补签", ev.index)
		}
	}
}
