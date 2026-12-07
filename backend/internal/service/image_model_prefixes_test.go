//go:build unit

package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestImageModelExtraPrefixesExtendBuiltinLists(t *testing.T) {
	t.Cleanup(func() { SetImageModelExtraPrefixes(nil) })

	// 未配置时保持原有行为：内置前缀命中，新模型不命中。
	SetImageModelExtraPrefixes(nil)
	require.True(t, IsGPTImageGenerationModel("gpt-image-1"))
	require.True(t, isImageGenerationModel("gemini-3-pro-image"))
	require.False(t, IsGPTImageGenerationModel("dall-e-4"))
	require.False(t, isImageGenerationModel("gemini-4-flash-image"))

	// 配置后 OpenAI 与 Gemini 两条识别路径都跟着扩展。
	SetImageModelExtraPrefixes([]string{" Dall-E-4 ", "", "gemini-4-flash-image"})
	require.True(t, IsGPTImageGenerationModel("dall-e-4"))
	require.True(t, IsGPTImageGenerationModel("DALL-E-4-turbo"))
	require.True(t, isImageGenerationModel("gemini-4-flash-image"))
	require.True(t, isImageGenerationModel("models/gemini-4-flash-image-preview"))
	// 内置前缀不受影响。
	require.True(t, IsGPTImageGenerationModel("gpt-image-1"))
	require.True(t, isImageGenerationModel("gemini-2.5-flash-image"))
	// 不相关模型仍不命中。
	require.False(t, IsGPTImageGenerationModel("gpt-5"))
	require.False(t, isImageGenerationModel("gemini-3-pro"))
}

func TestImageModelExtraPrefixesClearedByEmptySlice(t *testing.T) {
	t.Cleanup(func() { SetImageModelExtraPrefixes(nil) })

	SetImageModelExtraPrefixes([]string{"dall-e-4"})
	require.True(t, IsGPTImageGenerationModel("dall-e-4"))

	SetImageModelExtraPrefixes(nil)
	require.False(t, IsGPTImageGenerationModel("dall-e-4"))
}
