//go:build unit

// FORK: CC 非流式（缓冲）路径 signature_delta 组装回归用例：
// 上游返回带签名的 thinking 块时，缓冲组装必须保留 signature，让
// AnthropicToResponsesResponse 组出 anthropic-thinking-v1 信封，与流式分支和
// responses 非流式路径行为一致。

package service

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func ccBufferedSignedThinkingSSE(model string) string {
	return strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_sig","type":"message","role":"assistant","content":[],"model":"` + model + `","usage":{"input_tokens":10}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"plan"}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"signed"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"ok"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":1}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
		``,
	}, "\n")
}

// 直接验证缓冲 delta 组装函数：thinking_delta 与 signature_delta 必须都累加到
// 同一 thinking 块，AnthropicToResponsesResponse 才会产出与 responses 非流式
// 路径一致的信封内容。
func TestCCBufferedAnthropicSignatureDelta_AssemblesThinkingEnvelope(t *testing.T) {
	const model = "claude-opus-5-5"

	// responses 非流式路径作为对照基准。
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader(ccBufferedSignedThinkingSSE(model))),
	}
	_, err := (&GatewayService{}).handleResponsesBufferedStreamingResponse(resp, c, "public-claude", model, nil, time.Now(), apicompat.ResponsesClientToolMapping{})
	require.NoError(t, err)
	wantEnvelope := gjson.GetBytes(rec.Body.Bytes(), "output.0.encrypted_content").String()
	require.True(t, strings.HasPrefix(wantEnvelope, "anthropic-thinking-v1:"), rec.Body.String())

	finalResp := &apicompat.AnthropicResponse{
		Model:   model,
		Content: []apicompat.AnthropicContentBlock{{Type: "thinking"}},
	}
	toolInputs := make(map[int]*anthropicBufferedToolInputs)
	idx := 0
	applyAnthropicBufferedContentDelta(finalResp, toolInputs, &apicompat.AnthropicStreamEvent{
		Type:  "content_block_delta",
		Index: &idx,
		Delta: &apicompat.AnthropicDelta{Type: "thinking_delta", Thinking: "plan"},
	})
	applyAnthropicBufferedContentDelta(finalResp, toolInputs, &apicompat.AnthropicStreamEvent{
		Type:  "content_block_delta",
		Index: &idx,
		Delta: &apicompat.AnthropicDelta{Type: "signature_delta", Signature: "signed"},
	})
	require.Equal(t, "signed", finalResp.Content[0].Signature)

	responsesResp := apicompat.AnthropicToResponsesResponse(finalResp)
	require.Len(t, responsesResp.Output, 1)
	require.Equal(t, "reasoning", responsesResp.Output[0].Type)
	require.Equal(t, wantEnvelope, responsesResp.Output[0].EncryptedContent)

	rawPayload, err := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(wantEnvelope, "anthropic-thinking-v1:"))
	require.NoError(t, err)
	var payload struct {
		Thinking  string `json:"thinking"`
		Signature string `json:"signature"`
	}
	require.NoError(t, json.Unmarshal(rawPayload, &payload))
	require.Equal(t, "plan", payload.Thinking)
	require.Equal(t, "signed", payload.Signature)
}

// CC 两个非流式入口对同一份带签名 thinking 的上游流都必须正常出结果，且与
// responses 非流式路径一致地保留推理内容。
func TestCCBufferedAnthropicSignatureDelta_HandlersKeepSignedThinking(t *testing.T) {
	const model = "claude-opus-5-5"
	gin.SetMode(gin.TestMode)

	cases := []struct {
		name string
		call func(*http.Response, *gin.Context) error
	}{
		{
			name: "gateway chat completions",
			call: func(resp *http.Response, c *gin.Context) error {
				_, err := (&GatewayService{}).handleCCBufferedFromAnthropic(resp, c, "public-claude", model, nil, time.Now())
				return err
			},
		},
		{
			name: "openai native anthropic chat completions",
			call: func(resp *http.Response, c *gin.Context) error {
				_, err := newNativeAnthropicHangTestService(5).handleCCBufferedFromNativeAnthropic(resp, c, "public-claude", model, model, nil, time.Now())
				return err
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader(ccBufferedSignedThinkingSSE(model))),
			}
			require.NoError(t, tc.call(resp, c))
			require.Equal(t, http.StatusOK, rec.Code)
			require.Equal(t, "public-claude", gjson.GetBytes(rec.Body.Bytes(), "model").String())
			require.Equal(t, "plan", gjson.GetBytes(rec.Body.Bytes(), "choices.0.message.reasoning_content").String())
			require.Equal(t, "ok", gjson.GetBytes(rec.Body.Bytes(), "choices.0.message.content").String())
		})
	}
}
