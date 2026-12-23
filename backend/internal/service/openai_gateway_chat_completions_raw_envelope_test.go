//go:build unit

// FORK: C→C 直转非流式穿透 Cline 式信封的用例（CC-19 信封观察/安全标记/reasoning 归一化/
// 模型回写，CC-27 data.model 回写）。锁定「解包后改写、改写后包回」这条链：客户端仍拿到
// 信封形态，改写结果落在 data 里。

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

// clineEnvelope 是 Cline API 的非流式响应形态：顶层无 choices，正文在 data 里。
func clineEnvelope(t *testing.T, inner string) string {
	t.Helper()
	return `{"success":true,"data":` + inner + `}`
}

// 信封里的 reasoning 要被归一化成 reasoning_content，且输出仍是信封形态。
func TestForwardAsRawChatCompletions_NonStreamEnvelopedReasoningNormalized(t *testing.T) {
	gin.SetMode(gin.TestMode)

	account := rawChatCompletionsTestAccount()
	account.Extra = map[string]any{OpenAIChatReasoningContentExtraKey: true}
	account.Credentials["model_mapping"] = map[string]any{"public": "upstream-alias"}

	body := []byte(`{"model":"public","messages":[{"role":"user","content":"hi"}],"stream":false}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	envelope := clineEnvelope(t, `{"id":"gen_1","object":"chat.completion","model":"upstream-alias",`+
		`"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"ok","reasoning":"thought"}}],`+
		`"usage":{"prompt_tokens":6,"completion_tokens":3,"total_tokens":9}}`)
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}, "x-request-id": []string{"rid_envelope_reasoning"}},
		Body:       io.NopCloser(strings.NewReader(envelope)),
	}}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}

	result, err := svc.forwardAsRawChatCompletions(context.Background(), c, account, body, "")
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, 6, result.Usage.InputTokens, "信封内 usage 必须被计费提取到")

	out := rec.Body.String()
	require.True(t, gjson.ValidBytes(rec.Body.Bytes()), "输出必须是合法 JSON: %s", out)
	require.True(t, gjson.GetBytes(rec.Body.Bytes(), "success").Bool(), "必须保持信封形态: %s", out)
	require.True(t, gjson.GetBytes(rec.Body.Bytes(), "data.choices").IsArray(), "必须保持信封形态: %s", out)
	require.False(t, gjson.GetBytes(rec.Body.Bytes(), "choices").Exists(), "顶层不得凭空出现 choices")
	require.Equal(t, "thought", gjson.GetBytes(rec.Body.Bytes(), "data.choices.0.message.reasoning_content").String(),
		"信封内 reasoning 必须归一化成 reasoning_content")
}

// 信封里的 data.model 要按 model_mapping 回写成 public 名，顶层不得被加 model 键。
func TestForwardAsRawChatCompletions_NonStreamEnvelopeModelRewritten(t *testing.T) {
	gin.SetMode(gin.TestMode)

	account := rawChatCompletionsTestAccount()
	account.Credentials["model_mapping"] = map[string]any{"public": "ZHIPU/GLM-5.3"}

	body := []byte(`{"model":"public","messages":[{"role":"user","content":"hi"}],"stream":false}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	envelope := clineEnvelope(t, `{"id":"gen_2","object":"chat.completion","model":"zhipu/glm-5.3",`+
		`"choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}],`+
		`"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}, "x-request-id": []string{"rid_envelope_model"}},
		Body:       io.NopCloser(strings.NewReader(envelope)),
	}}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}

	result, err := svc.forwardAsRawChatCompletions(context.Background(), c, account, body, "")
	require.NoError(t, err)
	require.NotNil(t, result)

	out := rec.Body.String()
	require.True(t, gjson.GetBytes(rec.Body.Bytes(), "success").Bool(), "必须保持信封形态: %s", out)
	require.Equal(t, "public", gjson.GetBytes(rec.Body.Bytes(), "data.model").String(),
		"信封内 data.model 必须回写成 public 名: %s", out)
	require.False(t, gjson.GetBytes(rec.Body.Bytes(), "model").Exists(),
		"顶层原本没有 model 键，不得凭空添加: %s", out)
}

// 信封内 finish_reason=content_filter 时安全事件必须留证（此前只看顶层，取不到 choices）。
func TestForwardAsRawChatCompletions_NonStreamEnvelopeContentFilterMarked(t *testing.T) {
	gin.SetMode(gin.TestMode)

	body := []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"hi"}],"stream":false}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	envelope := clineEnvelope(t, `{"id":"gen_4","object":"chat.completion","model":"gpt-5.4",`+
		`"choices":[{"index":0,"finish_reason":"content_filter","message":{"role":"assistant","content":""}}],`+
		`"usage":{"prompt_tokens":1,"completion_tokens":0,"total_tokens":1}}`)
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}, "x-request-id": []string{"rid_envelope_filter"}},
		Body:       io.NopCloser(strings.NewReader(envelope)),
	}}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}

	result, err := svc.forwardAsRawChatCompletions(context.Background(), c, rawChatCompletionsTestAccount(), body, "")
	require.NoError(t, err)
	require.NotNil(t, result)

	mark := GetOpsOpenAISafety(c)
	require.NotNil(t, mark, "信封内 content_filter 必须留安全事件证据")
	require.Equal(t, "openai_safety:content_filter", mark.Category)
	require.Contains(t, mark.Body, "content_filter")
}

// ccDataEnvelopePresent 与 unwrapCCDataEnvelope 同源判定。
func TestCCDataEnvelopePresent(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want bool
	}{
		{name: "plain chat completion", body: `{"choices":[{"index":0}]}`, want: false},
		{name: "envelope", body: `{"success":true,"data":{"choices":[{"index":0}]}}`, want: true},
		{name: "data not object", body: `{"data":"choices"}`, want: false},
		{name: "data without choices", body: `{"data":{"model":"x"}}`, want: false},
		{name: "top-level choices wins", body: `{"choices":[],"data":{"choices":[]}}`, want: false},
		{name: "empty body", body: `{}`, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, ccDataEnvelopePresent([]byte(tc.body)))
		})
	}
}
