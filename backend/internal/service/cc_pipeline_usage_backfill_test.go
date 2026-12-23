//go:build unit

// FORK: CC-15 回退路径客户端可见 usage 零字段回填（CC-15 usage zero-field backfill）。
// 上游用 Anthropic 风格字段名（input_tokens/output_tokens）报用量时，严格提取能算出
// 计费值，但 apicompat.ChatUsage 解析不出任何字段，客户端会看到全 0。这里锁定回填
// 只填零字段、不覆盖已有值。

package service

import (
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// 流式：usage-only 分片用 Anthropic 风格字段名时，客户端可见 chunk.Usage 的
// 输入/输出/合计都要回填成与计费 result.Usage 一致的非 0 值。
func TestScanCCStream_UsageOnlyChunkBackfillsClientVisibleUsage(t *testing.T) {
	body := strings.Join([]string{
		`data: {"id":"c1","choices":[{"index":0,"delta":{"content":"hi"}}]}`,
		"",
		`data: {"id":"c1","choices":[],"usage":{"input_tokens":10,"output_tokens":5}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")

	st, chunks := runScanCCStream(t, body)

	require.NoError(t, st.Err)
	require.True(t, st.SawDone)
	require.Equal(t, 10, st.Usage.InputTokens)
	require.Equal(t, 5, st.Usage.OutputTokens)

	require.Len(t, chunks, 2)
	usage := chunks[1].Usage
	require.NotNil(t, usage, "usage-only 分片必须带 usage 交给下游")
	require.Equal(t, 10, usage.PromptTokens)
	require.Equal(t, 5, usage.CompletionTokens)
	require.Equal(t, 15, usage.TotalTokens, "total 按输入+输出补齐")
	require.Equal(t, st.Usage.InputTokens, usage.PromptTokens, "客户端可见值与计费值一致")
	require.Equal(t, st.Usage.OutputTokens, usage.CompletionTokens, "客户端可见值与计费值一致")
}

// 流式：chunk 已带 OpenAI 风格 usage 时回填不覆盖已有值。
func TestScanCCStream_UsageBackfillKeepsExistingValues(t *testing.T) {
	body := strings.Join([]string{
		`data: {"id":"c1","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")

	st, chunks := runScanCCStream(t, body)

	require.NoError(t, st.Err)
	require.Len(t, chunks, 1)
	require.NotNil(t, chunks[0].Usage)
	require.Equal(t, 7, chunks[0].Usage.PromptTokens)
	require.Equal(t, 3, chunks[0].Usage.CompletionTokens)
	require.Equal(t, 10, chunks[0].Usage.TotalTokens)
	require.Equal(t, 7, st.Usage.InputTokens)
}

// 流式：缓存字段回填进 prompt_tokens_details。
func TestScanCCStream_UsageBackfillFillsCacheTokens(t *testing.T) {
	body := strings.Join([]string{
		`data: {"id":"c1","choices":[],"usage":{"input_tokens":100,"output_tokens":5,"cache_read_input_tokens":80,"cache_creation_input_tokens":7}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")

	st, chunks := runScanCCStream(t, body)

	require.NoError(t, st.Err)
	require.Equal(t, 80, st.Usage.CacheReadInputTokens)
	require.Len(t, chunks, 1)
	require.NotNil(t, chunks[0].Usage)
	require.NotNil(t, chunks[0].Usage.PromptTokensDetails, "有缓存用量时必须建 prompt_tokens_details")
	require.Equal(t, 80, chunks[0].Usage.PromptTokensDetails.CachedTokens)
	require.Equal(t, 7, chunks[0].Usage.PromptTokensDetails.CacheCreationTokens)
}

// 非流式：Anthropic 风格 usage 下客户端可见 usage 与计费值一致（此前客户端看到全 0）。
func TestCCFallbackNonStream_AnthropicStyleUsageBackfilled(t *testing.T) {
	for _, inbound := range []string{"/v1/responses", "/v1/messages"} {
		t.Run(inbound, func(t *testing.T) {
			upstreamBody := `{"id":"chatcmpl_ok","object":"chat.completion","model":"gpt-5.4",` +
				`"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],` +
				`"usage":{"input_tokens":11,"output_tokens":4}}`
			rec, result, err := runCCFallbackNonStream(t, inbound, upstreamBody, nil)

			require.NoError(t, err)
			require.NotNil(t, result)
			require.Equal(t, 11, result.Usage.InputTokens)
			require.Equal(t, 4, result.Usage.OutputTokens)

			bodyUsage := gjson.GetBytes(rec.Body.Bytes(), "usage")
			require.Equal(t, 11, int(bodyUsage.Get("input_tokens").Int()), rec.Body.String())
			require.Equal(t, 4, int(bodyUsage.Get("output_tokens").Int()), rec.Body.String())
			if inbound == "/v1/responses" {
				require.Equal(t, 15, int(bodyUsage.Get("total_tokens").Int()), rec.Body.String())
			}
		})
	}
}

// fillCCUsageZeroFields 单元级：只填零字段，已有值一律不覆盖。
func TestFillCCUsageZeroFields(t *testing.T) {
	t.Run("nil target is no-op", func(t *testing.T) {
		require.NotPanics(t, func() {
			fillCCUsageZeroFields(nil, OpenAIUsage{InputTokens: 3, OutputTokens: 2})
		})
	})

	t.Run("empty target gets every zero field", func(t *testing.T) {
		target := &apicompat.ChatUsage{}
		fillCCUsageZeroFields(target, OpenAIUsage{
			InputTokens:              12,
			OutputTokens:             5,
			CacheReadInputTokens:     9,
			CacheCreationInputTokens: 2,
		})
		require.Equal(t, 12, target.PromptTokens)
		require.Equal(t, 5, target.CompletionTokens)
		require.Equal(t, 17, target.TotalTokens)
		require.NotNil(t, target.PromptTokensDetails)
		require.Equal(t, 9, target.PromptTokensDetails.CachedTokens)
		require.Equal(t, 2, target.PromptTokensDetails.CacheCreationTokens)
	})

	t.Run("existing values are kept", func(t *testing.T) {
		target := &apicompat.ChatUsage{
			PromptTokens:     1,
			CompletionTokens: 2,
			TotalTokens:      3,
			PromptTokensDetails: &apicompat.ChatTokenDetails{
				CachedTokens:        4,
				CacheCreationTokens: 6,
			},
		}
		fillCCUsageZeroFields(target, OpenAIUsage{
			InputTokens:              12,
			OutputTokens:             5,
			CacheReadInputTokens:     9,
			CacheCreationInputTokens: 2,
		})
		require.Equal(t, 1, target.PromptTokens)
		require.Equal(t, 2, target.CompletionTokens)
		require.Equal(t, 3, target.TotalTokens)
		require.Equal(t, 4, target.PromptTokensDetails.CachedTokens)
		require.Equal(t, 6, target.PromptTokensDetails.CacheCreationTokens)
	})

	t.Run("no cache fields leaves details untouched", func(t *testing.T) {
		target := &apicompat.ChatUsage{PromptTokens: 4, CompletionTokens: 1, TotalTokens: 5}
		fillCCUsageZeroFields(target, OpenAIUsage{InputTokens: 4, OutputTokens: 1})
		require.Nil(t, target.PromptTokensDetails, "无缓存用量时不凭空建 details")
	})

	t.Run("zero usage does not create details", func(t *testing.T) {
		target := &apicompat.ChatUsage{}
		fillCCUsageZeroFields(target, OpenAIUsage{})
		require.Nil(t, target.PromptTokensDetails)
		require.Zero(t, target.TotalTokens)
	})
}
