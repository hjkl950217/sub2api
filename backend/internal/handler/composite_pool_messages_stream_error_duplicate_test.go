//go:build unit

// FORK: composite pool 委派 M→C 链路已输出后流内错误不得再被 handler 追加 generic error 帧的回归用例。

package handler

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// 池委派 OpenAI 网关的 M→C 链在已输出正文后遇到流内 error：service 层已补发
// Anthropic event: error（api_error），handler 不得再追加 generic upstream_error
// 帧，否则客户端收到两帧错误。同时不得伪造 message_stop。
func TestCompositePoolMessagesDelegatedStreamErrorAfterOutputNoDuplicateFrame(t *testing.T) {
	h := newCompositePoolMessagesHarness(t, []*service.Account{poolKimiAccount(41601, 41011, 0)})
	stream := `data: {"id":"chatcmpl_1","object":"chat.completion.chunk","model":"kimi-k3","choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":null}]}` + "\n\n" +
		`data: {"error":{"type":"rate_limit_error","message":"x"}}` + "\n\n"
	h.openAIUpstream.respond = func(compositePoolUpstreamCall, int) *http.Response {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(stream)),
		}
	}

	body := `{"model":"my-model","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hello"}]}`
	c, rec := h.newRequest(t, "/v1/messages", body, service.PlatformAnthropic, service.PlatformKimi)
	h.handler.Messages(c)

	out := rec.Body.String()
	require.Contains(t, out, `"text":"hi"`, "正文必须送达客户端: %s", out)
	require.Equal(t, 1, strings.Count(out, "event: error"), "只能有一个 Anthropic error 事件: %s", out)
	require.Equal(t, 1, strings.Count(out, `"type":"error"`), "不得追加第二帧 error: %s", out)
	require.Contains(t, out, `"api_error"`, "错误帧应为 Anthropic api_error: %s", out)
	require.NotContains(t, out, `"upstream_error"`, "不得追加 generic error 帧: %s", out)
	require.NotContains(t, out, "Upstream request failed", "不得追加 generic fallback 消息: %s", out)
	require.NotContains(t, out, "event: message_stop", "流内错误不得伪造正常收尾: %s", out)
}
