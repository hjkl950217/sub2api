//go:build unit

// FORK: messages 回退 FirstTokenMs 与首输出判定口径的回归用例（二开新增测试文件）。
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

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
)

// messages 回退与 R→C 共用 scanCCStream，FirstTokenMs 由 chatChunkStartsResponsesOutput
// 决定：非 0 候选的正文与只有空白的推理都不算模型首个输出，因此不应记 FirstTokenMs。
func TestScanCCStream_FirstTokenMsIgnoresNonZeroChoiceAndBlankReasoning(t *testing.T) {
	account := rawChatCompletionsTestAccount()
	cases := []struct {
		name         string
		payload      string
		wantFirstTok bool
	}{
		{
			name:         "choice0_content",
			payload:      `{"id":"c1","choices":[{"index":0,"delta":{"content":"hi"}}]}`,
			wantFirstTok: true,
		},
		{
			name:         "choice1_content_only",
			payload:      `{"id":"c1","choices":[{"index":1,"delta":{"content":"hi"}}]}`,
			wantFirstTok: false,
		},
		{
			name:         "choice0_blank_reasoning_content",
			payload:      `{"id":"c1","choices":[{"index":0,"delta":{"reasoning_content":"   "}}]}`,
			wantFirstTok: false,
		},
		{
			name:         "choice0_blank_reasoning_alias",
			payload:      `{"id":"c1","choices":[{"index":0,"delta":{"reasoning":"\n\t"}}]}`,
			wantFirstTok: false,
		},
		{
			name:         "choice0_reasoning_content",
			payload:      `{"id":"c1","choices":[{"index":0,"delta":{"reasoning_content":"think"}}]}`,
			wantFirstTok: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := "data: " + tc.payload + "\n\ndata: [DONE]\n\n"
			svc := &OpenAIGatewayService{}
			resp := &http.Response{Body: io.NopCloser(strings.NewReader(body))}
			var chunks []apicompat.ChatCompletionsChunk
			st := svc.scanCCStream(nil, resp, account, "gpt-5.4", "messages", "req-ftm", time.Now(), func(chunk *apicompat.ChatCompletionsChunk) {
				chunks = append(chunks, *chunk)
			})
			require.Len(t, chunks, 1)
			if tc.wantFirstTok {
				require.NotNil(t, st.FirstTokenMs, "choice0 的真实输出必须记 FirstTokenMs")
			} else {
				require.Nil(t, st.FirstTokenMs, "非 0 候选与空白推理都不算首个输出")
			}
		})
	}
}

// messages 回退的 FirstTokenMs 走同一条共享判定：只有非 0 候选正文与空白推理
// 的上游流不能把首 token 时间记成已产出。
func TestForwardAsAnthropic_ChatFallbackFirstTokenMsIgnoresNonOutputChunks(t *testing.T) {
	gin.SetMode(gin.TestMode)

	body := []byte(`{"model":"gpt-5.4","max_tokens":32,"messages":[{"role":"user","content":"hello"}],"stream":true}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	upstreamBody := strings.Join([]string{
		`data: {"id":"chatcmpl_ftm","object":"chat.completion.chunk","model":"gpt-5.4","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"   "},"finish_reason":null}]}`,
		"",
		`data: {"id":"chatcmpl_ftm","object":"chat.completion.chunk","model":"gpt-5.4","choices":[{"index":1,"delta":{"content":"ignored"},"finish_reason":null}]}`,
		"",
		`data: {"id":"chatcmpl_ftm","object":"chat.completion.chunk","model":"gpt-5.4","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_msg_ftm"}},
		Body:       io.NopCloser(strings.NewReader(upstreamBody)),
	}}
	svc := &OpenAIGatewayService{
		cfg:          rawChatCompletionsTestConfig(),
		httpUpstream: upstream,
	}

	result, err := svc.ForwardAsAnthropic(context.Background(), c, forceChatMessagesFallbackAccount(), body, "", "")
	if err != nil {
		// 空响应换号路径：没有 FirstTokenMs 可记。
		var failoverErr *UpstreamFailoverError
		require.ErrorAs(t, err, &failoverErr)
		require.Nil(t, result)
		return
	}
	require.NotNil(t, result)
	require.Nil(t, result.FirstTokenMs, "非 0 候选与空白推理都不算 messages 回退的首个输出")
}
