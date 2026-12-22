//go:build unit

// FORK: Anthropic API Key 透传（M→M 平台路径）空签名 thinking 块补合成签名回归用例（二开新增）。

package service

import (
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

func newPassthroughThinkingTestService() *GatewayService {
	return &GatewayService{
		cfg: &config.Config{
			Gateway: config.GatewayConfig{
				MaxLineSize: defaultMaxLineSize,
			},
		},
		rateLimitService: &RateLimitService{},
	}
}

func TestGatewayService_AnthropicAPIKeyPassthrough_BackfillsEmptyThinkingSignatureStreaming(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)

	sse := strings.Join([]string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"msg_pt_sig","type":"message","role":"assistant","model":"claude-3-7-sonnet-20250219","content":[],"stop_reason":null,"usage":{"input_tokens":12,"output_tokens":4}}}`,
		"",
		"event: content_block_start",
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
		"",
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"plan"}}`,
		"",
		"event: content_block_stop",
		`data: {"type":"content_block_stop","index":0}`,
		"",
		"event: message_delta",
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":7}}`,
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
	svc := newPassthroughThinkingTestService()
	result, err := svc.handleStreamingResponseAnthropicAPIKeyPassthrough(context.Background(), resp, c, &Account{ID: 1}, time.Now(), "claude-3-7-sonnet-20250219")
	require.NoError(t, err)
	require.NotNil(t, result)

	events := parseNativeAnthropicSSEOutEvents(t, rec.Body.String())
	sigIdx, stopIdx := -1, -1
	for i, ev := range events {
		if ev.typ == "content_block_delta" && ev.deltaType == "signature_delta" && ev.index == 0 &&
			ev.signature == nativeAnthropicSyntheticThinkingSignature {
			sigIdx = i
		}
		if ev.typ == "content_block_stop" && ev.index == 0 {
			stopIdx = i
		}
	}
	require.NotEqual(t, -1, sigIdx, "空签名 thinking 块必须补发合成 signature_delta")
	require.NotEqual(t, -1, stopIdx, "缺少 content_block_stop")
	require.Less(t, sigIdx, stopIdx, "补签 signature_delta 必须位于 content_block_stop 之前")
}

func TestGatewayService_AnthropicAPIKeyPassthrough_BackfillsEmptyThinkingSignatureNonStreaming(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)

	body := `{"id":"msg_pt_sig","type":"message","role":"assistant","model":"claude-3-7-sonnet-20250219","content":[{"type":"thinking","thinking":"plan","signature":""},{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":5,"output_tokens":3}}`
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
	svc := newPassthroughThinkingTestService()
	usage, err := svc.handleNonStreamingResponseAnthropicAPIKeyPassthrough(context.Background(), resp, c, &Account{ID: 2})
	require.NoError(t, err)
	require.NotNil(t, usage)
	require.Contains(t, rec.Body.String(), `"signature":"`+nativeAnthropicSyntheticThinkingSignature+`"`,
		"非流式空签名 thinking 块必须补合成签名")
}

func TestGatewayService_AnthropicAPIKeyPassthrough_KeepsRealThinkingSignature(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)

	body := `{"id":"msg_pt_sig2","type":"message","role":"assistant","model":"claude-3-7-sonnet-20250219","content":[{"type":"thinking","thinking":"plan","signature":"real-signature"},{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":5,"output_tokens":3}}`
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
	svc := newPassthroughThinkingTestService()
	_, err := svc.handleNonStreamingResponseAnthropicAPIKeyPassthrough(context.Background(), resp, c, &Account{ID: 2})
	require.NoError(t, err)
	require.Contains(t, rec.Body.String(), `"signature":"real-signature"`, "真签名不得被覆盖")
	require.NotContains(t, rec.Body.String(), nativeAnthropicSyntheticThinkingSignature)
}
