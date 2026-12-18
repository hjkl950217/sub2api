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

	type frameInfo struct {
		event    string
		dataType string
		delta    string
	}
	var frames []frameInfo
	for _, frame := range strings.Split(recorder.Body.String(), "\n\n") {
		if strings.TrimSpace(frame) == "" {
			continue
		}
		eventName := ""
		data := ""
		for _, line := range strings.Split(frame, "\n") {
			if strings.HasPrefix(line, "event:") {
				eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			} else if strings.HasPrefix(line, "data:") {
				data += strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			}
		}
		require.NotEmpty(t, eventName, "每个 SSE 帧都必须有 event 行: %q", frame)
		require.NotEmpty(t, data, "每个 SSE 帧都必须有 data 行: %q", frame)
		var payload struct {
			Type  string `json:"type"`
			Delta struct {
				Type string `json:"type"`
			} `json:"delta"`
		}
		require.NoError(t, json.Unmarshal([]byte(data), &payload), "frame=%q", frame)
		require.NotEmpty(t, payload.Type)
		require.Equal(t, eventName, payload.Type, "每帧 event 名必须与 data.type 相同: %q", frame)
		frames = append(frames, frameInfo{event: eventName, dataType: payload.Type, delta: payload.Delta.Type})
	}

	var kinds []string
	sigIndex, stopIndex := -1, -1
	for i, f := range frames {
		kinds = append(kinds, f.dataType)
		if f.delta == "signature_delta" {
			sigIndex = i
		}
		if f.dataType == "content_block_stop" {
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

// parseNativeAnthropicSSEOutEvents 按 event: 行切分输出事件，避免无空行分帧的
// 输入把多个事件拼进同一个空行块时只能按字符串位置粗略判断。
func parseNativeAnthropicSSEOutEvents(t *testing.T, body string) []nativeAnthropicSSEOutEvent {
	t.Helper()
	var events []nativeAnthropicSSEOutEvent
	var current *nativeAnthropicSSEOutEvent
	flushCurrent := func() {
		if current != nil {
			events = append(events, *current)
			current = nil
		}
	}
	for _, line := range strings.Split(body, "\n") {
		switch {
		case strings.HasPrefix(line, "event:"):
			flushCurrent()
			current = &nativeAnthropicSSEOutEvent{eventName: strings.TrimSpace(strings.TrimPrefix(line, "event:"))}
		case strings.HasPrefix(line, "data:") && current != nil:
			payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			var parsed struct {
				Type  string `json:"type"`
				Index int    `json:"index"`
				Delta struct {
					Type      string `json:"type"`
					Signature string `json:"signature"`
				} `json:"delta"`
			}
			require.NoError(t, json.Unmarshal([]byte(payload), &parsed), "payload=%q", payload)
			current.typ = parsed.Type
			current.index = parsed.Index
			current.deltaType = parsed.Delta.Type
			current.signature = parsed.Delta.Signature
			require.Equal(t, current.eventName, parsed.Type, "event 名必须与 data.type 一致: %q", payload)
		}
	}
	flushCurrent()
	return events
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

// FORK-ANCHOR: native-anthropic-thinking-signature-multi-slot-test（二开：同一帧缓冲内多个无签名 thinking 块各自补签）
// 两个无签名 thinking 块的全部事件落在同一段尚未按空行刷出的缓冲里时，每个块都必须
// 在自己的 content_block_stop 之前收到同 index 的合成 signature_delta。
func TestRound6NativeSSEMultiThinkingBlocksInOneFrame(t *testing.T) {
	// 事件之间只有单换行，整段直到 stop1 之后才出现空行，因此两个块共用一次帧刷出。
	oneFrame := "event: content_block_start\n" +
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\n" +
		"event: content_block_delta\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"first\"}}\n" +
		"event: content_block_stop\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":0}\n" +
		"event: content_block_start\n" +
		"data: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\n" +
		"event: content_block_delta\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"second\"}}\n" +
		"event: content_block_stop\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":1}\n"
	recorder := nativeAnthropicStreamRecorder(t, nativeAnthropicThinkingSigSSEBody(oneFrame))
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
	oneFrame := "event: content_block_start\n" +
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\n" +
		"event: content_block_delta\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"hi\"}}\n" +
		"event: content_block_stop\n" +
		": ping\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":0}\n"
	recorder := nativeAnthropicStreamRecorder(t, nativeAnthropicThinkingSigSSEBody(oneFrame))

	want := nativeAnthropicSyntheticSigSSE(0) +
		"event: content_block_stop\n" +
		": ping\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":0}\n"
	require.Contains(t, recorder.Body.String(), want,
		"注释行夹在 event 与 data 之间时补签帧必须仍在 stop 事件之前")
}

// FORK-ANCHOR: native-anthropic-thinking-signature-insert-pos-test（二开：data 先于 event 且连续同类型事件不串位）
// data 先于 event、事件之间又没有空行时，前一个 content_block_stop 的 event 行
// 不能被误认成当前 content_block_stop 的 event 行，否则补签帧会插进上一个事件
// 的 data 与 event 之间，并把当前块的签名挂到错误的块上。
func TestRound8NativeSSEDataBeforeEventConsecutiveStops(t *testing.T) {
	oneFrame := "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\n" +
		"event: content_block_start\n" +
		"data: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\n" +
		"event: content_block_start\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"first\"}}\n" +
		"event: content_block_delta\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"second\"}}\n" +
		"event: content_block_delta\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":0}\n" +
		"event: content_block_stop\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":1}\n" +
		"event: content_block_stop\n"
	recorder := nativeAnthropicStreamRecorder(t, nativeAnthropicThinkingSigSSEBody(oneFrame))

	want := "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\n" +
		"event: content_block_start\n" +
		"data: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\n" +
		"event: content_block_start\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"first\"}}\n" +
		"event: content_block_delta\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"second\"}}\n" +
		"event: content_block_delta\n" +
		nativeAnthropicSyntheticSigSSE(0) +
		"data: {\"type\":\"content_block_stop\",\"index\":0}\n" +
		"event: content_block_stop\n" +
		nativeAnthropicSyntheticSigSSE(1) +
		"data: {\"type\":\"content_block_stop\",\"index\":1}\n" +
		"event: content_block_stop\n"
	require.Contains(t, recorder.Body.String(), want,
		"连续的 data+event 形式 content_block_stop 必须各自在自己的 data 行之前补签，不能插入上一事件的 data 与 event 之间")
}

// FORK-ANCHOR: native-anthropic-thinking-signature-insert-pos-event-first-test（二开：event 先于 data 且连续 stop 不串位）
// 与上一条相反的顺序（event 先于 data，事件间无空行）原本就应正确，改造后不得回归。
func TestRound8NativeSSEEventBeforeDataConsecutiveStops(t *testing.T) {
	oneFrame := "event: content_block_start\n" +
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\n" +
		"event: content_block_start\n" +
		"data: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\n" +
		"event: content_block_delta\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"first\"}}\n" +
		"event: content_block_delta\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"second\"}}\n" +
		"event: content_block_stop\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":0}\n" +
		"event: content_block_stop\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":1}\n"
	recorder := nativeAnthropicStreamRecorder(t, nativeAnthropicThinkingSigSSEBody(oneFrame))

	want := "event: content_block_start\n" +
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\n" +
		"event: content_block_start\n" +
		"data: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\n" +
		"event: content_block_delta\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"first\"}}\n" +
		"event: content_block_delta\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"second\"}}\n" +
		nativeAnthropicSyntheticSigSSE(0) +
		"event: content_block_stop\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":0}\n" +
		nativeAnthropicSyntheticSigSSE(1) +
		"event: content_block_stop\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":1}\n"
	require.Contains(t, recorder.Body.String(), want,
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
// 上游把 data 写在 event 之前时，补签帧不得插进上一个事件 data 行与其 event 行之间，
// 必须整帧落在对应 content_block_stop 事件之前。
func TestRound7NativeSSEDataBeforeEventOrderPreserved(t *testing.T) {
	oneFrame := "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\n" +
		"event: content_block_start\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"first\"}}\n" +
		"event: content_block_delta\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":0}\n" +
		"event: content_block_stop\n" +
		"data: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\n" +
		"event: content_block_start\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"second\"}}\n" +
		"event: content_block_delta\n" +
		"data: {\"type\":\"content_block_stop\",\"index\":1}\n" +
		"event: content_block_stop\n"
	recorder := nativeAnthropicStreamRecorder(t, nativeAnthropicThinkingSigSSEBody(oneFrame))

	sig0 := nativeAnthropicSyntheticSigSSE(0)
	sig1 := nativeAnthropicSyntheticSigSSE(1)
	want := "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\n" +
		"event: content_block_start\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"first\"}}\n" +
		"event: content_block_delta\n" +
		sig0 +
		"data: {\"type\":\"content_block_stop\",\"index\":0}\n" +
		"event: content_block_stop\n" +
		"data: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\",\"signature\":\"\"}}\n" +
		"event: content_block_start\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"second\"}}\n" +
		"event: content_block_delta\n" +
		sig1 +
		"data: {\"type\":\"content_block_stop\",\"index\":1}\n" +
		"event: content_block_stop\n"
	require.Contains(t, recorder.Body.String(), want,
		"data 先于 event 时必须保持「data+event 相邻」并在 stop 事件前插入整帧补签")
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
