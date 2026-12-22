//go:build unit

// FORK: M→M 原生直通与 Anthropic API Key 透传的多行 SSE data 帧回归用例
// （同一事件 JSON 拆到多条 data: 行，按 SSE 规范以换行拼接后观测 usage/终止事件/补签）。

package service

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type multilineSSEEvent struct {
	name    string
	payload string
}

// splitJSONForMultilineSSE 在首个顶层冒号（或顶层逗号）后把一段 JSON 拆成两段，
// 生成同一事件的两条 data: 行；两条以 "\n" 拼接后仍是合法 JSON。
func splitJSONForMultilineSSE(payload string) []string {
	inString := false
	escaped := false
	depth := 0
	splitAfter := -1
	for i := 0; i < len(payload); i++ {
		ch := payload[i]
		if inString {
			if escaped {
				escaped = false
				continue
			}
			switch ch {
			case '\\':
				escaped = true
			case '"':
				inString = false
			}
			continue
		}
		switch ch {
		case '"':
			inString = true
		case '{', '[':
			depth++
		case '}', ']':
			depth--
		case ':', ',':
			if depth == 1 && splitAfter == -1 {
				splitAfter = i
			}
		}
		if splitAfter != -1 {
			break
		}
	}
	if splitAfter == -1 || splitAfter == len(payload)-1 {
		return []string{payload}
	}
	return []string{payload[:splitAfter+1], payload[splitAfter+1:]}
}

func buildSingleLineSSE(events []multilineSSEEvent) string {
	var b strings.Builder
	for _, ev := range events {
		b.WriteString("event: " + ev.name + "\n")
		b.WriteString("data: " + ev.payload + "\n\n")
	}
	return b.String()
}

func buildMultilineSSE(events []multilineSSEEvent, dataFirst bool) string {
	var b strings.Builder
	for _, ev := range events {
		parts := splitJSONForMultilineSSE(ev.payload)
		if dataFirst {
			for _, part := range parts {
				b.WriteString("data: " + part + "\n")
			}
			b.WriteString("event: " + ev.name + "\n\n")
			continue
		}
		b.WriteString("event: " + ev.name + "\n")
		for _, part := range parts {
			b.WriteString("data: " + part + "\n")
		}
		b.WriteString("\n")
	}
	return b.String()
}

func buildDataOnlyMultilineSSE(events []multilineSSEEvent) string {
	var b strings.Builder
	for _, ev := range events {
		for _, part := range splitJSONForMultilineSSE(ev.payload) {
			b.WriteString("data: " + part + "\n")
		}
		b.WriteString("\n")
	}
	return b.String()
}

func runNativeAnthropicStreamForTest(t *testing.T, sse string) (*httptest.ResponseRecorder, *OpenAIForwardResult, error) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	body := []byte(`{"model":"k3","max_tokens":32,"stream":true,` +
		`"thinking":{"type":"enabled","budget_tokens":1024},` +
		`"messages":[{"role":"user","content":"hi"}]}`)
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(sse)),
	}}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	result, err := svc.ForwardAsAnthropic(context.Background(), c, nativeAnthropicTestAccount(), body, "", "")
	return recorder, result, err
}

func TestNativeAnthropicStreamingMultilineDataFrames(t *testing.T) {
	events := []multilineSSEEvent{
		{"message_start", `{"type":"message_start","message":{"id":"msg_ml","type":"message","role":"assistant","model":"k3","content":[],"stop_reason":null,"usage":{"input_tokens":12,"output_tokens":4}}}`},
		{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`},
		{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"multi line thought"}}`},
		{"content_block_stop", `{"type":"content_block_stop","index":0}`},
		{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":7}}`},
		{"message_stop", `{"type":"message_stop"}`},
	}

	_, baselineResult, err := runNativeAnthropicStreamForTest(t, buildSingleLineSSE(events))
	require.NoError(t, err, "单行 data 基线流应正常结束")
	require.NotNil(t, baselineResult)
	require.Equal(t, 12, baselineResult.Usage.InputTokens)
	require.Equal(t, 7, baselineResult.Usage.OutputTokens)

	for _, dataFirst := range []bool{false, true} {
		label := "event-before-data"
		if dataFirst {
			label = "data-before-event"
		}
		t.Run(label, func(t *testing.T) {
			recorder, result, err := runNativeAnthropicStreamForTest(t, buildMultilineSSE(events, dataFirst))
			require.NoError(t, err, "多行 data 帧不得误报 missing terminal event")
			require.NotNil(t, result)
			require.Equal(t, baselineResult.Usage.InputTokens, result.Usage.InputTokens, "多行 data 帧 usage 输入必须与拆行前一致")
			require.Equal(t, baselineResult.Usage.OutputTokens, result.Usage.OutputTokens, "多行 data 帧 usage 输出必须与拆行前一致")

			outEvents := parseNativeAnthropicSSEOutEvents(t, recorder.Body.String())
			sigIdx, stopIdx := -1, -1
			for i, ev := range outEvents {
				if ev.typ == "content_block_delta" && ev.deltaType == "signature_delta" && ev.index == 0 &&
					ev.signature == nativeAnthropicSyntheticThinkingSignature {
					if sigIdx == -1 {
						sigIdx = i
					}
				}
				if ev.typ == "content_block_stop" && ev.index == 0 {
					stopIdx = i
				}
			}
			require.NotEqual(t, -1, sigIdx, "无签名 thinking 块必须补发合成 signature_delta")
			require.NotEqual(t, -1, stopIdx, "缺失 content_block_stop")
			require.Equal(t, stopIdx-1, sigIdx, "补签 signature_delta 必须紧邻 content_block_stop 之前")
		})
	}

	t.Run("data-only-no-event-lines", func(t *testing.T) {
		recorder, result, err := runNativeAnthropicStreamForTest(t, buildDataOnlyMultilineSSE(events))
		require.NoError(t, err, "仅 data 行的多行帧也必须识别 message_stop 终止事件")
		require.NotNil(t, result)
		require.Equal(t, baselineResult.Usage.InputTokens, result.Usage.InputTokens)
		require.Equal(t, baselineResult.Usage.OutputTokens, result.Usage.OutputTokens)

		body := recorder.Body.String()
		// 无 event 行时上游只下发拆行的 data 行，补签帧必须作为独立事件插在 stop 数据行之前。
		stopPayloadLines := strings.Join(splitJSONForMultilineSSE(events[3].payload), "\n")
		wantStop := ""
		for _, line := range strings.Split(stopPayloadLines, "\n") {
			wantStop += "data: " + line + "\n"
		}
		require.Contains(t, body, nativeAnthropicSyntheticSigSSE(0)+wantStop,
			"补签帧必须紧邻拆行 content_block_stop 之前")
		stopAt := strings.Index(body, wantStop)
		sigAt := strings.Index(body, nativeAnthropicSyntheticSigSSE(0))
		require.NotEqual(t, -1, sigAt)
		require.NotEqual(t, -1, stopAt)
		require.Less(t, sigAt, stopAt, "补签帧必须在 content_block_stop 之前")
	})
}

func TestGatewayService_AnthropicAPIKeyPassthrough_MultilineSSEDataFrames(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)

	events := []multilineSSEEvent{
		{"message_start", `{"type":"message_start","message":{"id":"msg_pt_ml","type":"message","role":"assistant","model":"claude-3-7-sonnet-20250219","content":[],"stop_reason":null,"usage":{"input_tokens":12,"output_tokens":4}}}`},
		{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`},
		{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`},
		{"content_block_stop", `{"type":"content_block_stop","index":0}`},
		{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":7}}`},
		{"message_stop", `{"type":"message_stop"}`},
	}

	svc := &GatewayService{
		cfg: &config.Config{
			Gateway: config.GatewayConfig{
				MaxLineSize: defaultMaxLineSize,
			},
		},
		rateLimitService: &RateLimitService{},
	}

	sse := buildMultilineSSE(events, false)
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(sse)),
	}
	result, err := svc.handleStreamingResponseAnthropicAPIKeyPassthrough(context.Background(), resp, c, &Account{ID: 1}, time.Now(), "claude-3-7-sonnet-20250219")
	require.NoError(t, err, "多行 data 帧不得误报 missing terminal event")
	require.NotNil(t, result)
	require.NotNil(t, result.usage)
	require.Equal(t, 12, result.usage.InputTokens)
	require.Equal(t, 7, result.usage.OutputTokens)
	require.Contains(t, rec.Body.String(), "data: {\"type\":", "转发给客户端的字节应保持原始拆行 data")
}

// 非完整 JSON 的 data 残片不能跨事件残留到后续多行 data 帧里；否则后续 message_delta
// 的 usage 与 message_stop 的终止观测都会被吞掉，EOF 误报 missing terminal event。
func TestGatewayService_AnthropicAPIKeyPassthrough_StaleFrameDataClearedAtEventBoundary(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)

	svc := &GatewayService{
		cfg: &config.Config{
			Gateway: config.GatewayConfig{
				MaxLineSize: defaultMaxLineSize,
			},
		},
		rateLimitService: &RateLimitService{},
	}
	sse := strings.Join([]string{
		"data: not-json-fragment",
		"",
		"event: message_delta",
		`data: {"type":"message_delta",`,
		`data: "delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":7}}`,
		"",
		"event: message_stop",
		`data: {"type":"message_stop"}`,
		"",
	}, "\n")
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(sse)),
	}
	result, err := svc.handleStreamingResponseAnthropicAPIKeyPassthrough(context.Background(), resp, c, &Account{ID: 1}, time.Now(), "claude-3-7-sonnet-20250219")
	require.NoError(t, err, "残片 data 不应污染后续多行帧")
	require.NotNil(t, result)
	require.NotNil(t, result.usage)
	require.Equal(t, 7, result.usage.OutputTokens)
}

// 末事件 data 行之后、空行之前的读错误必须 flush 协议守卫缓冲，否则 message_stop
// 等已缓冲行丢失，客户端只能看到截断流。
func TestGatewayService_AnthropicAPIKeyPassthrough_ReadErrorAfterTerminalDataFlushesGuard(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)

	svc := &GatewayService{
		cfg: &config.Config{
			Gateway: config.GatewayConfig{
				MaxLineSize: defaultMaxLineSize,
			},
		},
		rateLimitService: &RateLimitService{},
	}
	sse := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"msg_r","type":"message","role":"assistant","model":"claude-3-7-sonnet-20250219","content":[],"stop_reason":null,"usage":{"input_tokens":12,"output_tokens":4}}}`,
		"",
		"event: content_block_start",
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`,
		"",
		"event: content_block_stop",
		`data: {"type":"content_block_stop","index":0}`,
		"",
		"event: message_delta",
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":7}}`,
		"",
		"event: message_stop",
		`data: {"type":"message_stop"}`,
	}, "\n")
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body: &streamReadCloser{
			payload: []byte(sse),
			err:     io.ErrUnexpectedEOF,
		},
	}
	result, err := svc.handleStreamingResponseAnthropicAPIKeyPassthrough(context.Background(), resp, c, &Account{ID: 1}, time.Now(), "claude-3-7-sonnet-20250219")
	require.NoError(t, err, "已观测到终止事件后的读错误仍应成功收尾")
	require.NotNil(t, result)
	require.Contains(t, rec.Body.String(), `"type":"message_stop"`, "guard 缓冲的终止事件必须在读错误时刷出")
}
