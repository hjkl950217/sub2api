//go:build unit

// FORK: 静默拒绝探测器 ObserveChatChunk 的 reasoning 别名识别用例（二开新增测试文件）。
package service

import (
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/stretchr/testify/require"
)

// ObserveChatChunk 既要识别 reasoning_content，也要识别 reasoning 别名，
// 否则只有别名推理的流会被误判成静默拒绝并触发 failover。
func TestOpenAIChatSilentRefusalDetectorObserveChatChunkReasoningAlias(t *testing.T) {
	finish := "stop"
	for _, field := range []string{"reasoning_content", "reasoning"} {
		t.Run(field, func(t *testing.T) {
			text := "alias thought"
			delta := apicompat.ChatDelta{}
			if field == "reasoning_content" {
				delta.ReasoningContent = &text
			} else {
				delta.Reasoning = &text
			}
			d := newOpenAIChatSilentRefusalDetector(openAISilentRefusalMinRequestBodyBytes)
			d.ObserveChatChunk(apicompat.ChatCompletionsChunk{
				Choices: []apicompat.ChatChunkChoice{{
					Index:        0,
					Delta:        delta,
					FinishReason: &finish,
				}},
			})

			require.True(t, d.ShouldReleaseClientOutput(), "reasoning 输出必须放行客户端内容")
			require.False(t, d.IsSilentRefusal(), "reasoning 输出不能被判成 silent refusal")
		})
	}
}
