//go:build unit

// FORK: native Anthropic 流终止事件与空流/缺终止 failover 判定用例。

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

// 上游以 Anthropic 标准 event: error 结束时，网关应视为终止事件，不再报
// missing terminal event 并按账号调度失败上报。
func TestNativeAnthropicStreamErrorIsTerminal(t *testing.T) {
	gin.SetMode(gin.TestMode)
	body := []byte(`{"model":"k3","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	raw := "event: message_start\n" +
		"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"k3\",\"content\":[],\"usage\":{\"input_tokens\":3,\"output_tokens\":0}}}\n\n" +
		"event: error\n" +
		"data: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"overloaded\"}}\n\n"
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(raw)),
	}}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	_, err := svc.ForwardAsAnthropic(context.Background(), c, nativeAnthropicTestAccount(), body, "", "")
	require.NoError(t, err)
	require.Contains(t, recorder.Body.String(), `"type":"error"`)
}

func nativeAnthropicEmptyStreamTestRun(t *testing.T, raw string) (*OpenAIForwardResult, error) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	body := []byte(`{"model":"k3","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(raw)),
	}}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	return svc.ForwardAsAnthropic(context.Background(), c, nativeAnthropicTestAccount(), body, "", "")
}

// FORK-ANCHOR: mm-low-native-empty-stream-failover-eof-test（二开：空流/缺终止的
// failover 判定用例——未输出内容换号，已输出保持普通 error）
func TestNativeAnthropicStreamEmptyBodyFailovers(t *testing.T) {
	result, err := nativeAnthropicEmptyStreamTestRun(t, "")
	var failover *UpstreamFailoverError
	require.ErrorAs(t, err, &failover)
	require.Nil(t, result, "换号场景不得同时返回结果")
	require.Equal(t, http.StatusBadGateway, failover.StatusCode)
	require.Contains(t, string(failover.ResponseBody), "Upstream stream ended without a response")
}

func TestNativeAnthropicStreamMissingTerminalAfterOutputIsPlainError(t *testing.T) {
	raw := "event: message_start\n" +
		"data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"k3\",\"content\":[],\"usage\":{\"input_tokens\":3,\"output_tokens\":0}}}\n\n"
	result, err := nativeAnthropicEmptyStreamTestRun(t, raw)
	require.Error(t, err)
	var failover *UpstreamFailoverError
	require.False(t, errors.As(err, &failover), "已输出内容后缺终止不得换号: %v", err)
	require.Contains(t, err.Error(), "missing terminal event")
	require.NotNil(t, result)
}

func TestNativeAnthropicStreamPingOnlyStillFailovers(t *testing.T) {
	raw := "event: ping\n" +
		"data: {\"type\":\"ping\"}\n\n"
	result, err := nativeAnthropicEmptyStreamTestRun(t, raw)
	var failover *UpstreamFailoverError
	require.ErrorAs(t, err, &failover)
	require.Nil(t, result)
	require.Equal(t, http.StatusBadGateway, failover.StatusCode)
}
