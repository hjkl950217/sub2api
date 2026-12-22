//go:build unit

// FORK: 平台 Anthropic C→M 路径的 SSE 帧读取回归用例（data-only、多行 data、
// event/data 顺序颠倒、event 名回填与 [DONE] 终止哨兵）。
package service

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func ccPlatformAnthropicFrameTestSSE() string {
	return strings.Join([]string{
		`data: {"type":"message_start","message":{"id":"msg_plat","type":"message","role":"assistant","model":"k3","content":[],"stop_reason":null,"usage":{"input_tokens":12,"output_tokens":0}}}`,
		"",
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		"",
		`data: {"type":"content_block_delta","index":0,`,
		`data: "delta":{"type":"text_delta","text":"hello"}}`,
		"",
		`data: {"type":"content_block_stop","index":0}`,
		"",
		`data: {"delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":7}}`,
		"event: message_delta",
		"",
		"data: [DONE]",
		"",
	}, "\n")
}

func TestForwardAsChatCompletions_PlatformAnthropicDataOnlyMultilineFramesStream(t *testing.T) {
	gin.SetMode(gin.TestMode)

	body := []byte(`{"model":"k3","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(ccPlatformAnthropicFrameTestSSE())),
	}}
	svc := &GatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
	account := &Account{ID: 1, Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "sk-test"}}

	result, err := svc.ForwardAsChatCompletions(context.Background(), c, account, body, nil)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, 12, result.Usage.InputTokens)
	require.Equal(t, 7, result.Usage.OutputTokens)
	out := rec.Body.String()
	require.Contains(t, out, `"content":"hello"`)
	require.Contains(t, out, "data: [DONE]")
}

func TestForwardAsChatCompletions_PlatformAnthropicEmptyStreamReturnsError(t *testing.T) {
	gin.SetMode(gin.TestMode)

	body := []byte(`{"model":"k3","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader("")),
	}}
	svc := &GatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
	account := &Account{ID: 1, Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "sk-test"}}

	result, err := svc.ForwardAsChatCompletions(context.Background(), c, account, body, nil)
	require.Error(t, err)
	require.Nil(t, result)
	require.Contains(t, rec.Body.String(), "empty_response")
	require.NotContains(t, rec.Body.String(), "data: [DONE]")
}

func TestForwardChatCompletionsViaNativeAnthropic_EmptyStreamReturnsError(t *testing.T) {
	gin.SetMode(gin.TestMode)

	body := []byte(`{"model":"k3","messages":[{"role":"user","content":"hi"}],"stream":true}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader("")),
	}}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
	result, err := svc.forwardChatCompletionsViaNativeAnthropic(context.Background(), c, nativeAnthropicTestAccount(), body, "")
	require.Error(t, err)
	require.NotNil(t, result)
	require.Contains(t, rec.Body.String(), "empty_response")
	require.NotContains(t, rec.Body.String(), "data: [DONE]")
}

func TestForwardAsChatCompletions_PlatformAnthropicDataOnlyMultilineFramesBuffered(t *testing.T) {
	gin.SetMode(gin.TestMode)

	body := []byte(`{"model":"k3","messages":[{"role":"user","content":"hi"}],"stream":false}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(ccPlatformAnthropicFrameTestSSE())),
	}}
	svc := &GatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
	account := &Account{ID: 1, Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "sk-test"}}

	result, err := svc.ForwardAsChatCompletions(context.Background(), c, account, body, nil)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, 12, result.Usage.InputTokens)
	require.Equal(t, 7, result.Usage.OutputTokens)
	require.Equal(t, http.StatusOK, rec.Code)
	out := rec.Body.String()
	require.Contains(t, out, `"content":"hello"`)
	require.Equal(t, "stop", gjson.Get(out, "choices.0.finish_reason").String())
}
