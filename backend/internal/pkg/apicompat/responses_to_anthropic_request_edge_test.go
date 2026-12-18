//go:build unit

package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// none/minimal 是 OpenAI 语义里的关闭或最低推理，不能映射成开启 thinking 加
// 默认 10240 预算。
func TestResponsesToAnthropicRequestEffortNoneSkipsThinking(t *testing.T) {
	for _, effort := range []string{"none", "minimal"} {
		req := &ResponsesRequest{
			Model:     "claude-sonnet-4-6",
			Input:     json.RawMessage(`[{"role":"user","content":"hi"}]`),
			Reasoning: &ResponsesReasoning{Effort: effort},
		}
		out, err := ResponsesToAnthropicRequestWithOptions(req, ResponsesAnthropicOptions{})
		require.NoError(t, err, "effort=%s", effort)
		require.Nil(t, out.Thinking, "effort=%s 不应开启 thinking", effort)
	}
}

// Anthropic 图片源支持 url 类型，http(s) 地址不再被丢弃；document 的 file 源
// 仍只接受 data URI。
func TestDataURIToAnthropicImageSourceAcceptsHTTPURL(t *testing.T) {
	src := dataURIToAnthropicImageSource("https://example.com/a.png")
	require.NotNil(t, src)
	require.Equal(t, "url", src.Type)
	require.Equal(t, "https://example.com/a.png", src.URL)
	require.Nil(t, dataURIToAnthropicFileSource("https://example.com/a.png"))
}

func TestResponsesStopToAnthropicStopSeqs(t *testing.T) {
	require.Equal(t, []string{"END"}, responsesStopToAnthropicStopSeqs(json.RawMessage(`"END"`)))
	require.Equal(t, []string{"a", "b"}, responsesStopToAnthropicStopSeqs(json.RawMessage(`["a","b"]`)))
	require.Nil(t, responsesStopToAnthropicStopSeqs(nil))
	require.Nil(t, responsesStopToAnthropicStopSeqs(json.RawMessage(`""`)))
}

// Responses 请求的 stop 要写进 Anthropic 的 stop_sequences。
func TestResponsesToAnthropicRequestMapsStop(t *testing.T) {
	req := &ResponsesRequest{
		Model: "claude-sonnet-4-6",
		Input: json.RawMessage(`[{"role":"user","content":"hi"}]`),
		Stop:  json.RawMessage(`["END","STOP"]`),
	}
	out, err := ResponsesToAnthropicRequestWithOptions(req, ResponsesAnthropicOptions{})
	require.NoError(t, err)
	require.Equal(t, []string{"END", "STOP"}, out.StopSeqs)
}
