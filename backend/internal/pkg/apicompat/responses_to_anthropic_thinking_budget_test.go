package apicompat

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// #6569: Anthropic rejects thinking.budget_tokens >= max_tokens. The matrix
// mirrors the reported probes on claude-opus-4-6, where every effort above
// medium returned 400 without max_output_tokens (Codex never sends it).
func TestResponsesToAnthropicRequestKeepsMaxTokensAboveThinkingBudget(t *testing.T) {
	intPtr := func(v int) *int { return &v }
	tests := []struct {
		name          string
		effort        string
		maxOutput     *int
		wantBudget    int
		wantMaxTokens int
		wantConflict  bool
	}{
		{name: "medium default fits", effort: "medium", wantBudget: 4096, wantMaxTokens: 8192},
		{name: "high default is raised", effort: "high", wantBudget: 10240, wantMaxTokens: 11240},
		// FORK-ANCHOR: responses-anthropic-max-tokens-effort-conflict（二开：显式值低于或等于
		// 预算不再被静默抬高，改为返回 *AnthropicRequestConflict 由调用方回 400）
		{name: "high 8192 conflicts", effort: "high", maxOutput: intPtr(8192), wantBudget: 10240, wantConflict: true},
		{name: "high 10000 conflicts", effort: "high", maxOutput: intPtr(10000), wantBudget: 10240, wantConflict: true},
		{name: "high equal to budget conflicts", effort: "high", maxOutput: intPtr(10240), wantBudget: 10240, wantConflict: true},
		{name: "high 12000 already fits", effort: "high", maxOutput: intPtr(12000), wantBudget: 10240, wantMaxTokens: 12000},
		{name: "xhigh default is raised", effort: "xhigh", wantBudget: 32768, wantMaxTokens: 33768},
		{name: "xhigh 32000 conflicts", effort: "xhigh", maxOutput: intPtr(32000), wantBudget: 32768, wantConflict: true},
		{name: "xhigh 64000 already fits", effort: "xhigh", maxOutput: intPtr(64000), wantBudget: 32768, wantMaxTokens: 64000},
		{name: "max default is raised", effort: "max", wantBudget: 32768, wantMaxTokens: 33768},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := ResponsesToAnthropicRequest(&ResponsesRequest{
				Model:           "claude-opus-4-6",
				Input:           json.RawMessage(`"hi"`),
				MaxOutputTokens: tt.maxOutput,
				Reasoning:       &ResponsesReasoning{Effort: tt.effort},
			})

			if tt.wantConflict {
				var conflict *AnthropicRequestConflict
				require.ErrorAs(t, err, &conflict)
				require.Nil(t, out)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, out.Thinking)
			require.Equal(t, "enabled", out.Thinking.Type)
			require.Equal(t, tt.wantBudget, out.Thinking.BudgetTokens)
			require.Equal(t, tt.wantMaxTokens, out.MaxTokens)
			require.Greater(t, out.MaxTokens, out.Thinking.BudgetTokens)
		})
	}
}

// FORK-ANCHOR: responses-anthropic-max-tokens-effort-conflict（二开：显式 max_output_tokens
// 低于 thinking 预算返回冲突错误的专项用例）
func TestResponsesToAnthropicRequestRejectsExplicitMaxTokensBelowThinkingBudget(t *testing.T) {
	intPtr := func(v int) *int { return &v }
	out, err := ResponsesToAnthropicRequest(&ResponsesRequest{
		Model:           "claude-opus-4-6",
		Input:           json.RawMessage(`"hi"`),
		MaxOutputTokens: intPtr(5000),
		Reasoning:       &ResponsesReasoning{Effort: "high"},
	})
	require.Nil(t, out)
	var conflict *AnthropicRequestConflict
	require.ErrorAs(t, err, &conflict)
	require.Contains(t, conflict.Error(), "5000")
	require.Contains(t, conflict.Error(), "10240")

	// 显式值高于预算时正常通过，不触发冲突。
	ok, err := ResponsesToAnthropicRequest(&ResponsesRequest{
		Model:           "claude-opus-4-6",
		Input:           json.RawMessage(`"hi"`),
		MaxOutputTokens: intPtr(20000),
		Reasoning:       &ResponsesReasoning{Effort: "high"},
	})
	require.NoError(t, err)
	require.Equal(t, 20000, ok.MaxTokens)
}

func TestResponsesToAnthropicRequestLeavesMaxTokensWithoutEnabledThinking(t *testing.T) {
	low, err := ResponsesToAnthropicRequest(&ResponsesRequest{
		Model: "claude-opus-4-6", Input: json.RawMessage(`"hi"`), Reasoning: &ResponsesReasoning{Effort: "low"},
	})
	require.NoError(t, err)
	require.Nil(t, low.Thinking)
	require.Equal(t, 8192, low.MaxTokens)

	noReasoning, err := ResponsesToAnthropicRequest(&ResponsesRequest{Model: "claude-opus-4-6", Input: json.RawMessage(`"hi"`)})
	require.NoError(t, err)
	require.Nil(t, noReasoning.Thinking)
	require.Equal(t, 8192, noReasoning.MaxTokens)
}

func TestEnsureMaxTokensAboveThinkingBudgetIgnoresNonEnabledThinking(t *testing.T) {
	adaptive := &AnthropicRequest{MaxTokens: 8192, Thinking: &AnthropicThinking{Type: "adaptive", BudgetTokens: 10240}}
	require.NoError(t, ensureMaxTokensAboveThinkingBudget(adaptive, false))
	require.Equal(t, 8192, adaptive.MaxTokens)

	require.NoError(t, ensureMaxTokensAboveThinkingBudget(nil, false))
	noThinking := &AnthropicRequest{MaxTokens: 100}
	require.NoError(t, ensureMaxTokensAboveThinkingBudget(noThinking, false))
	require.Equal(t, 100, noThinking.MaxTokens)

	// FORK-ANCHOR: responses-anthropic-max-tokens-effort-conflict（二开：显式标志只影响
	// enabled thinking 且低于预算时的行为——返回冲突错误而非抬高）
	explicitLow := &AnthropicRequest{MaxTokens: 100, Thinking: &AnthropicThinking{Type: "enabled", BudgetTokens: 10240}}
	var conflict *AnthropicRequestConflict
	require.ErrorAs(t, ensureMaxTokensAboveThinkingBudget(explicitLow, true), &conflict)
	require.Equal(t, 100, explicitLow.MaxTokens)
}
