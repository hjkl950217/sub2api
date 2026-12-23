//go:build unit

// FORK: CC-14 回归测试（Responses 形状入站在上游 /v1/responses 回 404 时，
// 不再进 raw Chat Completions 回退，落到既有错误链）。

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

// Responses 形状入站（有 input 无 messages）遇上上游 404：不得发起
// /v1/chat/completions 回退请求，客户端拿到的是既有错误形态而不是 raw CC 结果。
func TestForwardAsChatCompletions_ResponsesShapeSkipsRawFallback(t *testing.T) {
	gin.SetMode(gin.TestMode)

	body := []byte(`{"model":"gpt-5.4","input":"hello","stream":false}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusNotFound,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body: io.NopCloser(strings.NewReader(
			`{"error":{"message":"Not Found","type":"invalid_request_error"}}`)),
	}}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
	// Responses 能力未知（Extra 无标记）、非按模型分流：改前会命中 raw CC 回退。
	account := rawChatCompletionsTestAccount()

	result, err := svc.ForwardAsChatCompletions(context.Background(), c, account, body, "", "")

	require.Error(t, err)
	require.Nil(t, result)
	require.Len(t, upstream.requests, 1, "只应发出 /v1/responses 一次请求，不得再发 raw CC 回退")
	require.Contains(t, upstream.requests[0].URL.Path, "/v1/responses")
	require.NotContains(t, rec.Body.String(), `"choices"`, "不得把 raw CC 结果写给客户端")
	// 404 不在换号状态集合内，走端点自身错误链而非 UpstreamFailoverError。
	var failoverErr *UpstreamFailoverError
	require.False(t, errors.As(err, &failoverErr), "404 端点不存在不应触发换号: %v", err)
}

// 对照组：Chat 形状入站（有 messages 无 input）在同样条件下仍走 raw CC 回退。
func TestForwardAsChatCompletions_ChatShapeStillUsesRawFallback(t *testing.T) {
	gin.SetMode(gin.TestMode)

	body := []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"hi"}],"stream":false}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	notFound := &http.Response{
		StatusCode: http.StatusNotFound,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"Not Found"}}`)),
	}
	ccResponse := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body: io.NopCloser(strings.NewReader(
			`{"id":"chatcmpl_fb","object":"chat.completion","model":"gpt-5.4",` +
				`"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}],` +
				`"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`)),
	}
	// 第一次请求（/v1/responses）回 404，第二次（raw CC 回退）回 200。
	upstream := &httpUpstreamRecorder{
		resp:      notFound,
		responses: []*http.Response{notFound, ccResponse},
	}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
	account := rawChatCompletionsTestAccount()

	result, err := svc.ForwardAsChatCompletions(context.Background(), c, account, body, "", "")
	require.NoError(t, err)
	require.NotNil(t, result)
	require.GreaterOrEqual(t, len(upstream.requests), 2, "Chat 形状入站应仍走 raw CC 回退")
	require.Contains(t, upstream.requests[len(upstream.requests)-1].URL.Path, "/v1/chat/completions")
	require.Contains(t, rec.Body.String(), `"choices"`)
}
