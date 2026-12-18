//go:build unit

package apicompat

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestChatDeltaReasoningAliasEmpty_FallsBackWhenReasoningContentEmpty(t *testing.T) {
	empty := ""
	text := "思考内容"
	delta := ChatDelta{ReasoningContent: &empty, Reasoning: &text}

	got := delta.reasoningText()
	require.NotNil(t, got)
	require.Equal(t, "思考内容", *got, "空的 reasoning_content 应回退到 reasoning，与非流式一致")
}

func TestChatDeltaReasoningAliasEmpty_EmptyReasoningContentStaysPointer(t *testing.T) {
	empty := ""
	delta := ChatDelta{ReasoningContent: &empty}

	got := delta.reasoningText()
	require.NotNil(t, got)
	require.Equal(t, "", *got)
}
