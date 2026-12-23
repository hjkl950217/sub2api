package service

import (
	"net/url"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"go.uber.org/zap"
)

// FORK-ANCHOR: responses-anthropic-files-api-capability（二开：只有官方 Anthropic 端点
// 支持 Files API；第三方兼容上游收到 source.type=file 只会 400，能力位由调用方按 host 判定）
var filesAPIHosts = map[string]struct{}{"api.anthropic.com": {}}

func accountSupportsAnthropicFilesAPI(account *Account) bool {
	if account == nil {
		return false
	}
	baseURL := strings.TrimSpace(account.GetAnthropicProtocolBaseURL())
	if baseURL == "" {
		baseURL = strings.TrimSpace(account.GetBaseURL())
	}
	if baseURL == "" {
		return false
	}
	parsed, err := url.Parse(baseURL)
	if err != nil || parsed.Hostname() == "" {
		return false
	}
	_, ok := filesAPIHosts[strings.ToLower(parsed.Hostname())]
	return ok
}

// FORK-ANCHOR: rm-low-previous-response-id-dropped-warn（二开：Responses→Anthropic 链路
// 不支持 previous_response_id 续接，转换前统一 warn。日志只打前 8 位与总长度，不打全文，
// 避免续接 ID 进日志后被当作可用凭据回放。）
func warnDroppedPreviousResponseID(account *Account, model, prevID string) {
	if prevID == "" {
		return
	}
	prefix := prevID
	if len(prefix) > 8 {
		prefix = prefix[:8]
	}
	logger.L().Warn("previous_response_id dropped: anthropic upstream does not support it",
		zap.Int64("account_id", accountIDForLog(account)),
		zap.String("model", model),
		zap.String("prev_id_prefix", prefix),
		zap.Int("prev_id_len", len(prevID)),
	)
}

func accountIDForLog(account *Account) int64 {
	if account == nil {
		return 0
	}
	return account.ID
}

func responsesToAnthropicForAccount(req *apicompat.ResponsesRequest, account *Account) (*apicompat.AnthropicRequest, error) {
	// Claude 5.x and later support inline system messages per Anthropic API specification.
	// Earlier versions (3.x, 4.x) require system content to be hoisted to the top-level parameter.
	// Reference: https://docs.anthropic.com/en/docs/build-with-claude/extended-thinking#mid-conversation-system-messages
	//
	// Individual accounts can opt out via account.Extra["disable_mid_conversation_system"] if needed.
	supported := claude.SupportsMidConversationSystem(req.Model)
	disabled, _ := account.Extra["disable_mid_conversation_system"].(bool)

	return apicompat.ResponsesToAnthropicRequestWithOptions(req, apicompat.ResponsesAnthropicOptions{
		MidConversationSystem: account.Type == AccountTypeAPIKey && supported && !disabled,
		// FORK-ANCHOR: responses-anthropic-native-target（二开：原生 Anthropic 目标启用严格 effort 枚举与采样参数清理）
		NativeAnthropicTarget: true,
		// FORK-ANCHOR: responses-anthropic-files-api-capability（二开：非官方 Anthropic 端点禁用 file_id 源，降级为 text 占位）
		DisableFileSource: !accountSupportsAnthropicFilesAPI(account),
	})
}
