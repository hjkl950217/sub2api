//go:build unit

package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func newMessagesChatFallbackStreamContext(t *testing.T) (*httptest.ResponseRecorder, *gin.Context, []byte) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	body := []byte(`{"model":"gpt-5.4","max_tokens":32,"messages":[{"role":"user","content":"hello"}],"stream":true}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	return rec, c, body
}

func forwardMessagesChatFallbackStream(t *testing.T, rec *httptest.ResponseRecorder, c *gin.Context, body []byte, stream string) error {
	t.Helper()
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(stream)),
	}}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
	_, err := svc.ForwardAsAnthropic(context.Background(), c, forceChatMessagesFallbackAccount(), body, "", "")
	return err
}

// HTTP 200 + SSE 流内 error、且尚无正文时，应换号而不是把 200 空流当成正文截断。
func TestMessagesCCStreamErrorFailover_ReturnsFailoverBeforeOutput(t *testing.T) {
	rec, c, body := newMessagesChatFallbackStreamContext(t)
	stream := `data: {"error":{"type":"rate_limit_error","message":"x"}}` + "\n\n"

	err := forwardMessagesChatFallbackStream(t, rec, c, body, stream)

	var failoverErr *UpstreamFailoverError
	require.Error(t, err)
	require.True(t, errors.As(err, &failoverErr), "无正文的流内错误必须返回 UpstreamFailoverError，实际: %T: %v", err, err)
	require.False(t, c.Writer.Written(), "换号前不得写出响应")
	require.Empty(t, rec.Body.String())
}

// 已经输出正文后遇到流内错误，保持原行为：不换号；但必须补发 Anthropic event: error，
// 且不得伪造 message_stop（否则客户端把截断当成功收尾）。
func TestMessagesCCStreamErrorFailover_KeepsExistingBehaviorAfterOutput(t *testing.T) {
	rec, c, body := newMessagesChatFallbackStreamContext(t)
	stream := `data: {"id":"chatcmpl_1","object":"chat.completion.chunk","model":"gpt-5.4","choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":null}]}` + "\n\n" +
		`data: {"error":{"type":"rate_limit_error","message":"x"}}` + "\n\n"

	err := forwardMessagesChatFallbackStream(t, rec, c, body, stream)

	require.Error(t, err)
	var failoverErr *UpstreamFailoverError
	require.False(t, errors.As(err, &failoverErr), "已输出正文不得换号: %v", err)
	out := rec.Body.String()
	require.Contains(t, out, "hi")
	// FORK-ANCHOR: messages-cc-stream-error-after-output-sse-test（二开：已输出后流内错误补发 Anthropic error 事件）
	require.Contains(t, out, "event: error", "已输出后的流内错误必须补发 Anthropic error 事件: %s", out)
	require.Contains(t, out, `"type":"error"`)
	require.Contains(t, out, `"type":"api_error"`)
	require.Contains(t, out, `"message":"x"`)
	require.NotContains(t, out, "event: message_stop", "流内错误不得伪造正常收尾")
	require.True(t, IsResponseCommitted(c), "已输出后补发 error 帧必须标记响应已提交，避免 handler 再追加 generic error")
}
