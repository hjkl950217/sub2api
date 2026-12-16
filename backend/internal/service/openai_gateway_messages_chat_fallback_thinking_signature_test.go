//go:build unit

// FORK: CC 直桥（/v1/messages 强制 Chat Completions 回退）出站 anthropic 的
// 空 thinking 签名补合成签名端到端用例。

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

const ccBridgeSyntheticThinkingSignatureForTest = "sub2api-native-thought-v1"

func newChatFallbackAnthropicTestContext(t *testing.T, body string) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader([]byte(body)))
	c.Request.Header.Set("Content-Type", "application/json")
	return c, rec
}

func TestForwardAsAnthropic_ForceChatCompletionsNonStreamingBackfillsThinkingSignature(t *testing.T) {
	body := `{"model":"gpt-5.4","max_tokens":32,"messages":[{"role":"user","content":"hello"}],"stream":false}`
	c, rec := newChatFallbackAnthropicTestContext(t, body)

	upstreamJSON := `{"id":"chatcmpl_sig","object":"chat.completion","model":"gpt-5.4",` +
		`"choices":[{"index":0,"message":{"role":"assistant","reasoning_content":"think plan","content":"ok"},` +
		`"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}, "x-request-id": []string{"rid_msg_chat_sig_json"}},
		Body:       io.NopCloser(strings.NewReader(upstreamJSON)),
	}}
	svc := &OpenAIGatewayService{
		cfg:          rawChatCompletionsTestConfig(),
		httpUpstream: upstream,
	}

	result, err := svc.ForwardAsAnthropic(context.Background(), c, forceChatMessagesFallbackAccount(), []byte(body), "", "")
	require.NoError(t, err)
	require.NotNil(t, result)

	out := rec.Body.String()
	require.Equal(t, "thinking", gjson.Get(out, "content.0.type").String())
	require.Equal(t, "think plan", gjson.Get(out, "content.0.thinking").String())
	require.Equal(t, ccBridgeSyntheticThinkingSignatureForTest, gjson.Get(out, "content.0.signature").String())
	require.Equal(t, "ok", gjson.Get(out, "content.1.text").String())
}

func TestForwardAsAnthropic_ForceChatCompletionsStreamingBackfillsThinkingSignature(t *testing.T) {
	body := `{"model":"gpt-5.4","max_tokens":32,"messages":[{"role":"user","content":"hello"}],"stream":true}`
	c, rec := newChatFallbackAnthropicTestContext(t, body)

	upstreamBody := strings.Join([]string{
		`data: {"id":"chatcmpl_sig","object":"chat.completion.chunk","model":"gpt-5.4","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"think plan"},"finish_reason":null}]}`,
		"",
		`data: {"id":"chatcmpl_sig","object":"chat.completion.chunk","model":"gpt-5.4","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":null}]}`,
		"",
		`data: {"id":"chatcmpl_sig","object":"chat.completion.chunk","model":"gpt-5.4","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		"",
		`data: {"id":"chatcmpl_sig","object":"chat.completion.chunk","model":"gpt-5.4","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_msg_chat_sig_stream"}},
		Body:       io.NopCloser(strings.NewReader(upstreamBody)),
	}}
	svc := &OpenAIGatewayService{
		cfg:          rawChatCompletionsTestConfig(),
		httpUpstream: upstream,
	}

	result, err := svc.ForwardAsAnthropic(context.Background(), c, forceChatMessagesFallbackAccount(), []byte(body), "", "")
	require.NoError(t, err)
	require.NotNil(t, result)

	out := rec.Body.String()
	sigMarker := `"type":"signature_delta","signature":"` + ccBridgeSyntheticThinkingSignatureForTest + `"`
	sigIdx := strings.Index(out, sigMarker)
	require.NotEqual(t, -1, sigIdx, "流式 thinking 块关闭前应补发合成 signature_delta")
	require.Contains(t, out, `"type":"thinking"`)

	stopIdx := strings.Index(out, "event: content_block_stop")
	require.NotEqual(t, -1, stopIdx, "thinking 块应被关闭")
	require.Less(t, sigIdx, stopIdx, "signature_delta 必须在 thinking block 的 content_block_stop 之前")
	require.Contains(t, out, `"index":0,"delta":{"type":"signature_delta"`)
}
