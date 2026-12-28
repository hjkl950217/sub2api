package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/util/responseheaders"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
)

// FORK-ANCHOR: legacy-messages-normalize-mapped-model-forward-as-responses（二开：抽取 ForwardAsResponses
// 上游模型解析链，供 legacy 归一化与后续转换共享）
func resolveForwardAsResponsesUpstreamModel(account *Account, originalModel string) string {
	mappedModel := originalModel
	if account == nil {
		return mappedModel
	}
	if account.Type == AccountTypeAPIKey || account.Type == AccountTypeServiceAccount {
		mappedModel = account.GetMappedModel(originalModel)
	}
	if mappedModel == originalModel && account.Platform == PlatformAnthropic && account.Type == AccountTypeServiceAccount {
		normalized := normalizeVertexAnthropicModelID(claude.NormalizeModelID(originalModel))
		if normalized != originalModel {
			mappedModel = normalized
		}
	} else if mappedModel == originalModel && account.Platform == PlatformAnthropic && account.Type != AccountTypeAPIKey {
		normalized := claude.NormalizeModelID(originalModel)
		if normalized != originalModel {
			mappedModel = normalized
		}
	}
	return mappedModel
}

// ForwardAsResponses accepts an OpenAI Responses API request body, converts it
// to Anthropic Messages format, forwards to the Anthropic upstream, and converts
// the response back to Responses format. This enables OpenAI Responses API
// clients to access Anthropic models through Anthropic platform groups.
//
// The method follows the same pattern as OpenAIGatewayService.ForwardAsAnthropic
// but in reverse direction: Responses → Anthropic upstream → Responses.
func (s *GatewayService) ForwardAsResponses(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	parsed *ParsedRequest,
) (*ForwardResult, error) {
	startTime := time.Now()
	if err := rejectGeminiAccountOnAnthropicChain(account); err != nil {
		return nil, err
	}

	// FORK-ANCHOR: legacy-messages-normalize-mapped-model-forward-as-responses（二开：归一化前先按
	// 账号映射链解析目标模型，使采样门控与密文分流与最终发送模型一致）
	initialModel := gjson.GetBytes(body, "model").String()
	initialMappedModel := resolveForwardAsResponsesUpstreamModel(account, initialModel)
	normalizedBody, normalized, err := normalizeOpenAIResponsesLegacyIngressWithModel(s.cfg, initialMappedModel, body)
	if err != nil {
		return nil, err
	}
	if normalized {
		body = normalizedBody
	}
	if itemTypesBody, itemTypesChanged, itemTypesErr := normalizeOpenAIResponsesInputItemTypes(body); itemTypesErr != nil {
		return nil, itemTypesErr
	} else if itemTypesChanged {
		body = itemTypesBody
	}

	// 1. Lower Codex client-side tools to function tools understood by Anthropic.
	adaptedBody, clientToolMapping, err := adaptResponsesClientToolsForAnthropic(body)
	if err != nil {
		return nil, fmt.Errorf("adapt responses client tools: %w", err)
	}

	// 2. Parse Responses request
	var responsesReq apicompat.ResponsesRequest
	if err := json.Unmarshal(adaptedBody, &responsesReq); err != nil {
		return nil, fmt.Errorf("parse responses request: %w", err)
	}
	originalModel := responsesReq.Model
	clientStream := responsesReq.Stream

	// 3. Convert Responses → Anthropic
	// Resolve the final upstream model before model-specific conversion.
	// FORK-ANCHOR: legacy-messages-normalize-mapped-model-forward-as-responses（二开：映射链抽成
	// 共享 helper，归一化与后续转换使用同一目标模型）
	mappedModel := resolveForwardAsResponsesUpstreamModel(account, originalModel)
	if err := validateClaude55Request(body, mappedModel); err != nil {
		writeResponsesError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, err
	}
	responsesReq.Model = mappedModel
	// FORK-ANCHOR: rm-low-previous-response-id-dropped-warn（二开：转换前记录被丢弃的续接 ID）
	warnDroppedPreviousResponseID(account, mappedModel, responsesReq.PreviousResponseID)
	anthropicReq, err := responsesToAnthropicForAccount(&responsesReq, account)
	if err != nil {
		// FORK-ANCHOR: responses-anthropic-max-tokens-effort-conflict（二开：显式 max_output_tokens
		// 低于 thinking 预算是参数冲突，回 400 说明，不走 failover 换号）
		var conflict *apicompat.AnthropicRequestConflict
		if errors.As(err, &conflict) {
			writeResponsesError(c, http.StatusBadRequest, "invalid_request_error", conflict.Error())
			return nil, err
		}
		if isClaude55SignedThinkingModel(mappedModel) {
			writeResponsesError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		}
		return nil, fmt.Errorf("convert responses to anthropic: %w", err)
	}

	// 3. Force upstream streaming (Anthropic works best with streaming)
	anthropicReq.Stream = true
	reqStream := true

	logger.L().Debug("gateway forward_as_responses: model mapping applied",
		zap.Int64("account_id", account.ID),
		zap.String("original_model", originalModel),
		zap.String("mapped_model", mappedModel),
		zap.Bool("client_stream", clientStream),
	)

	// 5. Marshal Anthropic request body
	anthropicBody, err := json.Marshal(anthropicReq)
	if err != nil {
		return nil, fmt.Errorf("marshal anthropic request: %w", err)
	}

	// FORK-ANCHOR: responses-forward-filter-websearch-history（二开：Responses→Anthropic 转换后
	// 剥离仿真 web_search 历史块，与 openai_gateway_responses_anthropic_native.go 对齐）
	// FORK-ANCHOR: responses-forward-strip-empty-text-blocks（二开：补 StripEmptyTextBlocks，
	// 与 openai_gateway_responses_anthropic_native.go 的预过滤链对齐）
	anthropicBody = StripEmptyTextBlocks(FilterWebSearchHistoryBlocks(anthropicBody, mappedModel))

	// 6. Apply Claude Code mimicry for OAuth accounts (non-Claude-Code endpoints).
	// OpenAI Responses 协议进来的请求永远不是 Claude Code 客户端，所以对 OAuth 账号
	// 必须完整执行 /v1/messages 主路径上的伪装链路（system 重写 + normalize + metadata 注入），
	// 否则会被 Anthropic 判为第三方应用并扣 extra usage。
	// 见 applyClaudeCodeOAuthMimicryToBody 的 godoc。
	isClaudeCode := false
	shouldMimicClaudeCode := account.IsOAuth() && !isClaudeCode

	if shouldMimicClaudeCode {
		anthropicBody = s.applyClaudeCodeOAuthMimicryToBody(ctx, c, account, anthropicBody, anthropicReq.System, mappedModel)
	}

	// 7. 注入随对话前进的缓存断点并强制执行 cache_control 块数量限制。
	// Responses 客户端（Codex 等）本身不带 cache_control，不注入断点的话
	// 只有上游自己打在 tools 上的固定前缀会被缓存写一次，后续轮次永远只读不写。
	anthropicBody = applyResponsesAnthropicCacheBreakpoints(anthropicBody, mappedModel)
	anthropicBody = enforceCacheControlLimit(anthropicBody)

	// Anthropic API Key / 自定义 endpoint 的兼容路径补齐会话信号。
	anthropicBody, compatSessionID := applyCompatAnthropicSessionID(anthropicBody, account, c, "")

	// 8. Get access token
	token, tokenType, err := s.GetAccessToken(ctx, account)
	if err != nil {
		return nil, fmt.Errorf("get access token: %w", err)
	}

	// 9. Get proxy URL
	proxyURL := AccountProxyURLFailClosed(account)

	// 10. Build and send the request, recovering a concurrent token rotation once.
	var upstreamReq *http.Request
	var forwardedBody []byte
	var resp *http.Response
	for retriedRotatedToken := false; ; {
		upstreamCtx, releaseUpstreamCtx := detachStreamUpstreamContext(ctx, reqStream)
		upstreamReq, forwardedBody, err = s.buildUpstreamRequest(upstreamCtx, c, account, anthropicBody, token, tokenType, mappedModel, reqStream, shouldMimicClaudeCode)
		releaseUpstreamCtx()
		if err != nil {
			return nil, fmt.Errorf("build upstream request: %w", err)
		}
		resp, err = s.httpUpstream.DoWithTLS(upstreamReq, proxyURL, account.ID, account.Concurrency, s.tlsFPProfileService.ResolveTLSProfile(account))
		if err != nil {
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			return nil, s.handleUpstreamTransportError(ctx, c, account, err, OpsUpstreamErrorEvent{
				UpstreamURL: safeUpstreamURL(upstreamReq.URL.String()),
			})
		}
		if resp.StatusCode == http.StatusUnauthorized && !retriedRotatedToken {
			if rotatedToken := s.rotatedClaudeAccessToken(ctx, account, token); rotatedToken != "" {
				_ = resp.Body.Close()
				token = rotatedToken
				retriedRotatedToken = true
				continue
			}
		}
		break
	}
	if compatSessionID != "" {
		setHeaderRaw(upstreamReq.Header, "X-Claude-Code-Session-Id", compatSessionID)
	}
	defer func() { _ = resp.Body.Close() }()

	// Bill the final Anthropic effort after conversion and account normalization.
	// For example, OpenAI xhigh is forwarded as output_config.effort=max.
	reasoningEffort := NormalizeClaudeOutputEffort(gjson.GetBytes(forwardedBody, "output_config.effort").String())
	reasoningEffort = ApplyThinkingEnabledFallback(reasoningEffort, forwardedBody, mappedModel)

	// 12. Handle error response with failover
	if resp.StatusCode >= 400 {
		respBody, _ := s.readUpstreamErrorBody(resp)
		_ = resp.Body.Close()
		resp.Body = io.NopCloser(bytes.NewReader(respBody))

		upstreamMsg := strings.TrimSpace(extractUpstreamErrorMessage(respBody))
		upstreamMsg = sanitizeUpstreamErrorMessage(upstreamMsg)

		safeguardHit := MarkClaudeSafeguardError(c, claudeAccountPlatform(account), resp.StatusCode, respBody, nil)

		// Apply account policies even for statuses outside the default failover list.
		shouldDisable := false
		if !safeguardHit && s.rateLimitService != nil {
			shouldDisable = s.rateLimitService.HandleUpstreamError(ctx, account, resp.StatusCode, resp.Header, respBody, mappedModel)
		}
		if !safeguardHit && (shouldDisable || s.shouldFailoverUpstreamError(resp.StatusCode)) {
			appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
				ProxyID:            opsUpstreamProxyID(account),
				ProxyName:          opsUpstreamProxyName(account),
				Platform:           account.Platform,
				AccountID:          account.ID,
				AccountName:        account.Name,
				UpstreamStatusCode: resp.StatusCode,
				UpstreamRequestID:  resp.Header.Get("x-request-id"),
				Kind:               "failover",
				Message:            upstreamMsg,
			})
			return nil, &UpstreamFailoverError{
				StatusCode:             resp.StatusCode,
				ResponseBody:           respBody,
				RetryableOnSameAccount: !shouldDisable && account.IsPoolMode() && account.IsPoolModeRetryableStatus(resp.StatusCode),
			}
		}

		// Non-failover error: keep the upstream status in Ops, but do not leak
		// upstream-only statuses or messages (for example 410 Gone from a
		// migrated base URL) to the client. Configured passthrough rules win.
		setOpsUpstreamError(c, resp.StatusCode, upstreamMsg, "")
		appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
			ProxyID:            opsUpstreamProxyID(account),
			ProxyName:          opsUpstreamProxyName(account),
			Platform:           account.Platform,
			AccountID:          account.ID,
			AccountName:        account.Name,
			UpstreamStatusCode: resp.StatusCode,
			UpstreamRequestID:  resp.Header.Get("x-request-id"),
			Kind:               "http_error",
			Message:            upstreamMsg,
		})
		if status, errType, errMsg, matched := applyErrorPassthroughRule(
			c, account.Platform, resp.StatusCode, respBody,
			http.StatusBadGateway, "server_error", "Upstream request failed",
		); matched {
			writeResponsesError(c, status, errType, errMsg)
			return nil, fmt.Errorf("upstream error: %d (passthrough rule matched)", resp.StatusCode)
		}

		statusCode, message := mapCompatClientError(resp.StatusCode, upstreamMsg)
		if account != nil && account.IsBedrock() && isBedrockContentFilterError(resp.StatusCode, respBody) && upstreamMsg != "" {
			statusCode, message = http.StatusBadRequest, upstreamMsg
		}
		errCode := "server_error"
		if statusCode == http.StatusBadRequest && GetOpsCyberPolicy(c) != nil {
			errCode = "invalid_request_error"
		}
		writeResponsesError(c, statusCode, errCode, message)
		return nil, fmt.Errorf("upstream error: %d %s", resp.StatusCode, upstreamMsg)
	}

	if resp.StatusCode >= 200 && resp.StatusCode < 300 && s.rateLimitService != nil && account.IsAnthropicOAuthOrSetupToken() {
		s.rateLimitService.UpdateSessionWindow(ctx, account, resp.Header)
	}

	// 13. Handle normal response (convert Anthropic → Responses)
	var result *ForwardResult
	var handleErr error
	if clientStream {
		writerSizeBeforeStream := c.Writer.Size()
		result, handleErr = s.handleResponsesStreamingResponse(resp, c, originalModel, mappedModel, reasoningEffort, startTime, clientToolMapping)
		var sseErr *sseStreamErrorEventError
		switch {
		case errors.As(handleErr, &sseErr):
			var partialUsage *ClaudeUsage
			if result != nil {
				partialUsage = &result.Usage
			} else if sseErr.ObservedUsage != nil {
				partialUsage = sseErr.ObservedUsage
			}
			if MarkClaudeSafeguardError(c, claudeAccountPlatform(account), http.StatusOK, []byte(sseErr.RawData), partialUsage) {
				msg := ""
				if mark := GetOpsCyberPolicy(c); mark != nil {
					msg = mark.Message
				}
				if msg == "" {
					msg = "Request blocked by upstream safeguards"
				}
				setOpsUpstreamError(c, http.StatusBadRequest, msg, truncateString(sseErr.RawData, 2048))
				if c.Writer.Size() == writerSizeBeforeStream {
					writeResponsesError(c, http.StatusBadRequest, "invalid_request_error", msg)
				}
				return result, fmt.Errorf("claude safeguard: %s", msg)
			}
			// FORK-ANCHOR: sse-error-safe-after-comment-write (二开：Responses 路径的流内 error 帧
			// 尚未携带注释后可安全切换的标记，维持 false，行为与合并前一致)
			return nil, s.sseStreamErrorEventFailover(ctx, c, account, resp, sseErr.RawData, mappedModel, c.Writer.Size() != writerSizeBeforeStream, false)
		case errors.Is(handleErr, errAnthropicNativeStreamIdle) && s.rateLimitService != nil:
			s.rateLimitService.HandleStreamTimeout(ctx, account, originalModel)
		}
	} else {
		result, handleErr = s.handleResponsesBufferedStreamingResponse(resp, c, originalModel, mappedModel, reasoningEffort, startTime, clientToolMapping)
	}

	if result != nil {
		UpdateOpsCyberPolicyUsage(c, result.Usage.InputTokens+result.Usage.CacheCreationInputTokens+result.Usage.CacheReadInputTokens, result.Usage.OutputTokens)
	}
	return result, handleErr
}

func adaptResponsesClientToolsForAnthropic(body []byte) ([]byte, apicompat.ResponsesClientToolMapping, error) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var requestBody map[string]any
	if err := decoder.Decode(&requestBody); err != nil {
		return body, apicompat.ResponsesClientToolMapping{}, err
	}
	additionalToolsChanged, err := liftResponsesAdditionalTools(requestBody)
	if err != nil {
		return body, apicompat.ResponsesClientToolMapping{}, err
	}

	mapping, changed, err := apicompat.AdaptResponsesClientTools(requestBody)
	if err != nil {
		return body, apicompat.ResponsesClientToolMapping{}, err
	}
	changed = changed || additionalToolsChanged
	if !changed {
		return body, mapping, nil
	}
	rebuilt, err := json.Marshal(requestBody)
	if err != nil {
		return body, apicompat.ResponsesClientToolMapping{}, err
	}
	return rebuilt, mapping, nil
}

func liftResponsesAdditionalTools(requestBody map[string]any) (bool, error) {
	input, ok := requestBody["input"].([]any)
	if !ok {
		return false, nil
	}

	tools, _ := requestBody["tools"].([]any)
	kept := make([]any, 0, len(input))
	changed := false
	for _, raw := range input {
		item, ok := raw.(map[string]any)
		if !ok || strings.TrimSpace(fmt.Sprint(item["type"])) != "additional_tools" {
			kept = append(kept, raw)
			continue
		}
		additional, ok := item["tools"].([]any)
		if !ok {
			return false, fmt.Errorf("additional_tools.tools must be an array")
		}
		tools = append(tools, additional...)
		changed = true
	}
	if !changed {
		return false, nil
	}
	requestBody["tools"] = tools
	requestBody["input"] = kept
	return true, nil
}

// ExtractResponsesReasoningEffortFromBody reads Responses API reasoning.effort
// and normalizes it for usage logging.
func ExtractResponsesReasoningEffortFromBody(body []byte, modelCandidates ...string) *string {
	model := firstNonEmpty(modelCandidates...)
	if model == "" {
		model = strings.TrimSpace(gjson.GetBytes(body, "model").String())
	}
	if _, inputEffort := latestResponsesInputEffort(body, recognizedResponsesEffort(model)); inputEffort != "" {
		normalized := normalizeOpenAIUsageReasoningEffort(inputEffort, model)
		if normalized == "" {
			return nil
		}
		return &normalized
	}
	if hasGPT63ModelCandidate(model) && hasResponsesExperimentalPersistent(body) {
		value := ReasoningEffortPersistent
		return &value
	}
	raw := strings.TrimSpace(gjson.GetBytes(body, "reasoning.effort").String())
	if raw == "" {
		raw = strings.TrimSpace(gjson.GetBytes(body, "reasoning_effort").String())
	}
	if raw == "" {
		return nil
	}
	normalized := normalizeOpenAIUsageReasoningEffort(raw, model)
	if normalized == "" {
		return nil
	}
	return &normalized
}

func mergeAnthropicUsage(dst *ClaudeUsage, src apicompat.AnthropicUsage) {
	if dst == nil {
		return
	}

	cacheReadTokens := max(src.CacheReadInputTokens, 0)
	hasCacheReadTokens := src.CacheReadInputTokensPresent || src.CacheReadInputTokens != 0
	if cacheReadTokens == 0 && (src.CachedTokensPresent || src.CachedTokens != 0) {
		cacheReadTokens = max(src.CachedTokens, 0)
		hasCacheReadTokens = true
	}
	if cacheReadTokens == 0 && src.PromptTokensDetails != nil && (src.PromptTokensDetails.CachedTokensPresent || src.PromptTokensDetails.CachedTokens != 0) {
		cacheReadTokens = max(src.PromptTokensDetails.CachedTokens, 0)
		hasCacheReadTokens = true
	}
	if cacheReadTokens == 0 && src.PromptCacheHitTokens != nil {
		cacheReadTokens = max(*src.PromptCacheHitTokens, 0)
		hasCacheReadTokens = true
	}
	mergeAnthropicCacheCreationUsage(dst, src)

	// Some Anthropic-compatible providers retain OpenAI-style prompt/cache
	// fields. Prefer those authoritative totals or hit/miss buckets over the
	// overloaded input_tokens field. This covers Kimi's changing stream
	// semantics as well as GLM/DeepSeek cache aliases.
	if src.PromptTokens <= 0 && src.PromptCacheHitTokens == nil && src.PromptCacheMissTokens == nil && !dst.promptTotalPresent {
		// Without an authoritative prompt total or miss bucket, input_tokens is
		// provider-specific: it may already be the uncached bucket, or it may be
		// a total from an earlier event. Do not infer a subtraction merely because
		// a later event contains cache buckets; that would corrupt providers whose
		// stream uses independent input and cache fields.
		if src.InputTokens > 0 {
			dst.InputTokens = src.InputTokens
		}
	}

	if hasCacheReadTokens && (cacheReadTokens > 0 || dst.CacheReadInputTokens <= 0) {
		dst.CacheReadInputTokens = cacheReadTokens
	}
	normalizeAnthropicPromptTotal(dst, src.PromptTokens, src.PromptCacheMissTokens)
	if src.OutputTokens > 0 {
		dst.OutputTokens = src.OutputTokens
	}
	if src.OutputTokensDetails != nil {
		dst.thinkingTokens = src.OutputTokensDetails.ThinkingTokens
		dst.thinkingTokensPresent = true
	}
}

func normalizeAnthropicPromptTotal(usage *ClaudeUsage, promptTokens int, promptCacheMissTokens *int) {
	if promptCacheMissTokens != nil {
		usage.promptTotalPresent = false
		usage.InputTokens = max(*promptCacheMissTokens, 0)
		return
	}
	if promptTokens > 0 {
		usage.promptTotalTokens = promptTokens
		usage.promptTotalPresent = true
	}
	if usage.promptTotalPresent {
		usage.InputTokens = max(usage.promptTotalTokens-usage.CacheReadInputTokens-usage.CacheCreationInputTokens, 0)
	}
}

func mergeAnthropicCacheCreationUsage(dst *ClaudeUsage, src apicompat.AnthropicUsage) {
	if src.HasCacheCreationInputTokens() && (src.CacheCreationInputTokens > 0 || dst.CacheCreationInputTokens <= 0) {
		dst.CacheCreationInputTokens = max(src.CacheCreationInputTokens, 0)
		dst.cacheCreationInputTokensPresent = true
		dst.cacheCreationInputTokensFromDetails = false
	}
	if src.CacheCreation != nil {
		if src.CacheCreation.Ephemeral5mInputTokens != nil {
			dst.CacheCreation5mTokens = max(*src.CacheCreation.Ephemeral5mInputTokens, 0)
		}
		if src.CacheCreation.Ephemeral1hInputTokens != nil {
			dst.CacheCreation1hTokens = max(*src.CacheCreation.Ephemeral1hInputTokens, 0)
		}
		if (!dst.cacheCreationInputTokensPresent || dst.cacheCreationInputTokensFromDetails || dst.CacheCreationInputTokens <= 0) && (src.CacheCreation.Ephemeral5mInputTokens != nil || src.CacheCreation.Ephemeral1hInputTokens != nil) {
			dst.CacheCreationInputTokens = dst.CacheCreation5mTokens + dst.CacheCreation1hTokens
			dst.cacheCreationInputTokensFromDetails = true
		}
	}
}

func mergeRawAnthropicCacheCreationUsage(node gjson.Result, dst *ClaudeUsage) {
	aggregate := node.Get("cache_creation_input_tokens")
	aggregateValue := 0
	if aggregate.Type == gjson.Number {
		aggregateValue = int(aggregate.Int())
	}
	usage := apicompat.AnthropicUsage{
		CacheCreationInputTokens:        aggregateValue,
		CacheCreationInputTokensPresent: aggregate.Type == gjson.Number,
		CacheCreation:                   &apicompat.AnthropicCacheCreation{},
	}
	if tokens := node.Get("cache_creation.ephemeral_5m_input_tokens"); tokens.Type == gjson.Number {
		value := int(tokens.Int())
		usage.CacheCreation.Ephemeral5mInputTokens = &value
	}
	if tokens := node.Get("cache_creation.ephemeral_1h_input_tokens"); tokens.Type == gjson.Number {
		value := int(tokens.Int())
		usage.CacheCreation.Ephemeral1hInputTokens = &value
	}
	mergeAnthropicCacheCreationUsage(dst, usage)
}

func syncAnthropicResponsesUsage(state *apicompat.AnthropicEventToResponsesState, usage ClaudeUsage) {
	state.InputTokens = usage.InputTokens
	state.OutputTokens = usage.OutputTokens
	state.CacheReadInputTokens = usage.CacheReadInputTokens
	state.CacheCreationInputTokens = usage.CacheCreationInputTokens
}

func normalizeAnthropicEventUsageForResponses(event *apicompat.AnthropicStreamEvent, usage ClaudeUsage) {
	normalize := func(dst *apicompat.AnthropicUsage) {
		if dst == nil {
			return
		}
		dst.InputTokens = usage.InputTokens
		dst.OutputTokens = usage.OutputTokens
		dst.CacheReadInputTokens = usage.CacheReadInputTokens
		dst.CacheCreationInputTokens = usage.CacheCreationInputTokens
		dst.CacheCreationInputTokensPresent = true
		dst.CacheCreation = nil
		if usage.thinkingTokensPresent {
			dst.OutputTokensDetails = &apicompat.AnthropicOutputTokensDetails{ThinkingTokens: usage.thinkingTokens}
		}
	}
	normalize(event.Usage)
	if event.Message != nil {
		normalize(&event.Message.Usage)
	}
}

// parseAnthropicSSEField parses an SSE field line in the form "field:value" or "field: value".
// According to the SSE spec (https://html.spec.whatwg.org/multipage/server-sent-events.html#event-stream-interpretation),
// the space after the colon is optional. This function handles both formats.
func parseAnthropicSSEField(line, field string) (string, bool) {
	prefix := field + ":"
	if !strings.HasPrefix(line, prefix) {
		return "", false
	}
	return strings.TrimSpace(strings.TrimPrefix(line, prefix)), true
}

// FORK-ANCHOR: forward-as-responses-frame-accumulator（二开：网关 Anthropic→Responses 路径改为按完整
// SSE 帧累积，与 native 路径一致——帧内接受任意顺序 event/data 行、多行 data 以 \n 拼接、忽略注释/id/retry，
// 不再丢弃帧 event 名、也不再整帧跳过只有 data 没有 event 的帧）
// anthropicSSEFrameAccumulator 以真正空行（去尾部 \r 后为空）为帧边界累积 SSE 帧。
type anthropicSSEFrameAccumulator struct {
	eventName string
	dataLines []string
}

// addLine 吸收一行；返回 ok=true 表示一个完整帧到达，此时 event 为帧 event 名、
// payload 为拼接后的 data（多行以换行连接）。
func (a *anthropicSSEFrameAccumulator) addLine(line string) (event, payload string, ok bool) {
	if strings.TrimRight(line, "\r") == "" {
		return a.flush()
	}
	if strings.HasPrefix(line, ":") {
		// 注释/心跳行。
		return "", "", false
	}
	if data, isData := extractOpenAISSEDataLine(line); isData {
		a.dataLines = append(a.dataLines, data)
		return "", "", false
	}
	if name, isEvent := parseAnthropicSSEField(line, "event"); isEvent {
		a.eventName = name
		return "", "", false
	}
	// id:/retry: 等其他字段与事件负载无关，忽略。
	return "", "", false
}

// flush 在没有帧边界收尾时释放尚未派发的帧（流自然结束）。
func (a *anthropicSSEFrameAccumulator) flush() (event, payload string, ok bool) {
	if len(a.dataLines) == 0 && a.eventName == "" {
		return "", "", false
	}
	event, payload = a.eventName, strings.Join(a.dataLines, "\n")
	a.eventName = ""
	a.dataLines = nil
	return event, payload, true
}

// handleResponsesBufferedStreamingResponse reads all Anthropic SSE events from
// the upstream streaming response, assembles them into a complete Anthropic
// response, converts to Responses API JSON format, and writes it to the client.
func (s *GatewayService) handleResponsesBufferedStreamingResponse(
	resp *http.Response,
	c *gin.Context,
	originalModel string,
	mappedModel string,
	reasoningEffort *string,
	startTime time.Time,
	clientToolMapping apicompat.ResponsesClientToolMapping,
) (*ForwardResult, error) {
	observer := beginUpstreamResponseModelObservation(c)
	requestID := resp.Header.Get("x-request-id")

	scanner := bufio.NewScanner(resp.Body)
	maxLineSize := defaultMaxLineSize
	if s.cfg != nil && s.cfg.Gateway.MaxLineSize > 0 {
		maxLineSize = s.cfg.Gateway.MaxLineSize
	}
	scanner.Buffer(make([]byte, 0, 64*1024), maxLineSize)
	scanner.Split(newBoundedSSESplit(s.cfg, maxLineSize, nil))

	// Accumulate the final Anthropic response from streaming events
	var finalResp *apicompat.AnthropicResponse
	var usage ClaudeUsage
	sawMessageStop := false
	streamStatus := &anthropicCompatStream{body: resp.Body}
	// FORK-ANCHOR: responses-anthropic-buffered-tool-seed（二开：缓冲组装的工具参数种子与 delta 状态）
	toolInputs := make(map[int]*anthropicBufferedToolInputs)

	// FORK-ANCHOR: forward-as-responses-frame-accumulator（二开：按完整 SSE 帧累积，补回帧 event 名与 data-only 帧）
	frames := &anthropicSSEFrameAccumulator{}
	handleFrame := func(eventType, payload string) bool {
		if payload == "" {
			return true
		}
		// data:[DONE] 视为正常终止。
		if strings.TrimSpace(payload) == "[DONE]" {
			sawMessageStop = true
			return false
		}

		var event apicompat.AnthropicStreamEvent
		if err := json.Unmarshal([]byte(payload), &event); err != nil {
			logger.L().Warn("forward_as_responses buffered: failed to parse event",
				zap.Error(err),
				zap.String("request_id", requestID),
				zap.String("event_type", eventType),
			)
			return true
		}
		// FORK-ANCHOR: forward-as-responses-frame-accumulator（二开：payload 缺 type 时用帧 event 名回填）
		if event.Type == "" {
			event.Type = eventType
		}

		observer.ObserveAnthropic([]byte(payload))
		MarkClaudeRefusalPayload(c, "", []byte(payload), &usage)
		streamStatus.observe(&event, payload)
		if streamStatus.upstreamErrType != "" {
			return false
		}

		// message_start carries the initial response structure
		if event.Type == "message_start" && event.Message != nil {
			finalResp = event.Message
			mergeAnthropicUsage(&usage, event.Message.Usage)
		}
		if event.Type == "message_stop" {
			sawMessageStop = true
		}

		// message_delta carries final usage and stop_reason
		if event.Type == "message_delta" {
			if event.Usage != nil {
				mergeAnthropicUsage(&usage, *event.Usage)
			}
			if event.Delta != nil && event.Delta.StopReason != "" && finalResp != nil {
				finalResp.StopReason = apicompat.AnthropicStopReasonPtr(event.Delta.StopReason)
			}
		}

		// Accumulate content blocks
		if event.Type == "content_block_start" && event.ContentBlock != nil && finalResp != nil {
			finalResp.Content = append(finalResp.Content, *event.ContentBlock)
			// FORK-ANCHOR: responses-anthropic-buffered-tool-seed（二开：记录 content_block_start 内联工具参数种子）
			if event.ContentBlock.Type == "tool_use" {
				idx := len(finalResp.Content) - 1
				toolInputs[idx] = &anthropicBufferedToolInputs{seed: event.ContentBlock.Input}
			}
		}
		if event.Type == "content_block_delta" && event.Delta != nil && finalResp != nil {
			// FORK-ANCHOR: responses-anthropic-buffered-tool-missing-index（二开：缺 index 的 delta 回退到唯一在开块；有 delta 时 deltas 胜出丢弃种子）
			fallbackIdx := -1
			if event.Index == nil && len(finalResp.Content) == 1 {
				fallbackIdx = 0
			}
			applyAnthropicBufferedInputDelta(finalResp, toolInputs, &event, fallbackIdx)
		}
		return true
	}

	for scanner.Scan() {
		if eventType, payload, ok := frames.addLine(scanner.Text()); ok {
			if !handleFrame(eventType, payload) {
				break
			}
		}
	}
	// 帧尾没有空行收尾时释放最后一个帧。
	if streamStatus.upstreamErrType == "" && !sawMessageStop {
		if eventType, payload, ok := frames.flush(); ok {
			handleFrame(eventType, payload)
		}
	}

	if err := scanner.Err(); err != nil {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			logger.L().Warn("forward_as_responses buffered: read error",
				zap.Error(err),
				zap.String("request_id", requestID),
			)
		}
	}

	streamStatus.readErr = scanner.Err()
	if failure := streamStatus.failure(); failure != nil {
		_ = resp.Body.Close()
		// FORK-ANCHOR: compat-buffered-failover-on-no-usage
		// 未观测到 usage 时不写响应，交给 handler 换号重试（issue #7797）。
		if !claudeUsageObserved(usage) {
			return nil, newAnthropicCompatBufferedFailoverError(failure.message)
		}
		statusCode, errCode := http.StatusBadGateway, "server_error"
		if streamStatus.upstreamErrPayload != "" && MarkClaudeSafeguardError(c, "", http.StatusOK, []byte(streamStatus.upstreamErrPayload), &usage) {
			statusCode, errCode = http.StatusBadRequest, "invalid_request_error"
		}
		writeResponsesError(c, statusCode, errCode, failure.message)
		return &ForwardResult{
			UpstreamResponseModel:         observer.Model(),
			UpstreamResponseModelConflict: observer.Conflict(),
			UpstreamResponseServiceTier:   observer.ServiceTier(),
			RequestID:                     requestID, UpstreamHeaders: resp.Header, Usage: usage,
			Model: originalModel, UpstreamModel: mappedModel, ReasoningEffort: reasoningEffort,
			Duration: time.Since(startTime),
		}, failure.err
	}

	if finalResp == nil {
		if !claudeUsageObserved(usage) {
			return nil, newAnthropicCompatBufferedFailoverError("Upstream stream ended without a response")
		}
		writeResponsesError(c, http.StatusBadGateway, "server_error", "Upstream stream ended without a response")
		return bufferedCompatPartialResult(resp, requestID, usage, originalModel, mappedModel, reasoningEffort, startTime),
			fmt.Errorf("stream usage incomplete: upstream stream ended without response")
	}

	// 没有 message_stop 说明上游被截断：已计量 usage 时返回 502 并照常计费，
	// FORK-ANCHOR: compat-buffered-truncation-responses
	// 未计量时换号重试（issue #7797）。
	if !sawMessageStop {
		if !claudeUsageObserved(usage) {
			return nil, newAnthropicCompatBufferedFailoverError("Upstream stream ended before completion")
		}
		writeResponsesError(c, http.StatusBadGateway, "server_error", "Upstream stream ended before completion")
		return bufferedCompatPartialResult(resp, requestID, usage, originalModel, mappedModel, reasoningEffort, startTime),
			fmt.Errorf("stream usage incomplete: missing terminal event")
	}

	// Update usage from accumulated delta
	normalizeAnthropicEventUsageForResponses(&apicompat.AnthropicStreamEvent{Message: finalResp}, usage)

	// FORK-ANCHOR: responses-anthropic-buffered-tool-seed（二开：写回前把工具参数结算成合法 JSON）
	finalizeAnthropicBufferedToolInputs(finalResp, toolInputs)

	// Convert to Responses format
	if isClaude55SignedThinkingModel(mappedModel) {
		finalResp.Model = mappedModel
	}
	responsesResp := apicompat.AnthropicToResponsesResponse(finalResp)
	responsesResp.Model = originalModel // Use original model name

	if s.responseHeaderFilter != nil {
		responseheaders.WriteFilteredHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
	}
	// 非流式响应必须是 application/json。上游被强制流式后会返回
	// Content-Type: text/event-stream，经 WriteFilteredHeaders 透传后会污染
	// 响应头；而 c.Data/c.JSON 走 Gin 的 writeContentType（仅当头不存在时才设置），
	// 无法覆盖已存在的 SSE 头。这里显式 Set 强制改回 JSON，避免下游中间层
	// （如 new-api）按 Content-Type 误判为流式。
	c.Writer.Header().Set("Content-Type", "application/json; charset=utf-8")
	if respBytes, err := json.Marshal(responsesResp); err == nil {
		respBytes = reverseToolNamesIfPresent(c, respBytes)
		respBytes, _, err = apicompat.RestoreResponsesClientToolPayload(respBytes, clientToolMapping)
		if err != nil {
			return nil, fmt.Errorf("restore responses client tools: %w", err)
		}
		c.Data(http.StatusOK, "application/json; charset=utf-8", respBytes)
	} else {
		c.JSON(http.StatusOK, responsesResp)
	}

	return &ForwardResult{
		UpstreamResponseModel:         observer.Model(),
		UpstreamResponseModelConflict: observer.Conflict(),
		UpstreamResponseServiceTier:   observer.ServiceTier(),
		RequestID:                     requestID,
		UpstreamHeaders:               resp.Header,
		Usage:                         usage,
		Model:                         originalModel,
		UpstreamModel:                 mappedModel,
		ReasoningEffort:               reasoningEffort,
		Stream:                        false,
		Duration:                      time.Since(startTime),
	}, nil
}

// handleResponsesStreamingResponse reads Anthropic SSE events from upstream,
// converts each to Responses SSE events, and writes them to the client.
func (s *GatewayService) handleResponsesStreamingResponse(
	resp *http.Response,
	c *gin.Context,
	originalModel string,
	mappedModel string,
	reasoningEffort *string,
	startTime time.Time,
	clientToolMapping apicompat.ResponsesClientToolMapping,
) (*ForwardResult, error) {
	observer := beginUpstreamResponseModelObservation(c)
	requestID := resp.Header.Get("x-request-id")

	if s.responseHeaderFilter != nil {
		responseheaders.WriteFilteredHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
	}
	c.Writer.Header().Set("Content-Type", "text/event-stream")
	c.Writer.Header().Set("Cache-Control", "no-cache")
	c.Writer.Header().Set("Connection", "keep-alive")
	c.Writer.Header().Set("X-Accel-Buffering", "no")
	c.Writer.WriteHeader(http.StatusOK)

	state := apicompat.NewAnthropicEventToResponsesState()
	state.Model = originalModel
	state.PreserveThinkingSignatures = isClaude55SignedThinkingModel(mappedModel)
	clientToolRestorer := apicompat.NewResponsesClientToolStreamRestorer(clientToolMapping)
	toolNameRestorer := newToolNameStreamRestorer(toolNameRewriteFromContext(c))
	var usage ClaudeUsage
	var firstTokenMs *int
	firstChunk := true
	writerSizeBeforeStream := c.Writer.Size()

	stream := newAnthropicCompatStream(s.cfg, c, resp, "forward_as_responses", requestID)
	defer stream.stop()

	resultWithUsage := func() *ForwardResult {
		return &ForwardResult{
			UpstreamResponseModel:         observer.Model(),
			UpstreamResponseModelConflict: observer.Conflict(),
			UpstreamResponseServiceTier:   observer.ServiceTier(),
			RequestID:                     requestID,
			UpstreamHeaders:               resp.Header,
			Usage:                         usage,
			Model:                         originalModel,
			UpstreamModel:                 mappedModel,
			ReasoningEffort:               reasoningEffort,
			Stream:                        true,
			Duration:                      time.Since(startTime),
			FirstTokenMs:                  firstTokenMs,
			ClientDisconnect:              stream.clientDisconnected,
		}
	}

	// processEvent handles a single parsed Anthropic SSE event.
	processEvent := func(event *apicompat.AnthropicStreamEvent) {
		if firstChunk && event.Type != "ping" {
			firstChunk = false
			ms := int(time.Since(startTime).Milliseconds())
			firstTokenMs = &ms
		}

		// Extract usage from message_delta
		if event.Type == "message_delta" && event.Usage != nil {
			mergeAnthropicUsage(&usage, *event.Usage)
		}
		// Also capture usage from message_start
		if event.Type == "message_start" && event.Message != nil {
			mergeAnthropicUsage(&usage, event.Message.Usage)
		}
		if stream.clientDisconnected {
			return
		}

		// Keep the terminal Responses usage aligned with the normalized billing
		// buckets. Normalize the converter input too, so message handlers cannot
		// restore the provider's overlapping raw input total.
		syncAnthropicResponsesUsage(state, usage)
		normalizeAnthropicEventUsageForResponses(event, usage)

		// Convert to Responses events
		events := apicompat.AnthropicEventToResponsesEvents(event, state)
		for _, evt := range events {
			payload, err := json.Marshal(evt)
			if err != nil {
				logger.L().Warn("forward_as_responses stream: failed to marshal event",
					zap.Error(err),
					zap.String("request_id", requestID),
				)
				continue
			}
			payload = reverseToolNamesIfPresent(c, payload)
			payloads, _, err := clientToolRestorer.RestoreEvent(payload)
			if err != nil {
				logger.L().Warn("forward_as_responses stream: failed to restore client tools",
					zap.Error(err),
					zap.String("request_id", requestID),
				)
				continue
			}
			for _, restored := range payloads {
				eventType := gjson.GetBytes(restored, "type").String()
				if _, err := fmt.Fprintf(c.Writer, "event: %s\ndata: %s\n\n", eventType, restored); err != nil {
					stream.markClientDisconnected()
					return
				}
			}
		}
		if len(events) > 0 {
			c.Writer.Flush()
		}
	}

	finalizeStream := func() (*ForwardResult, error) {
		if failure := stream.failure(); failure != nil {
			return finishAnthropicCompatStreamFailure(c, writerSizeBeforeStream, failure, resultWithUsage(), func() {
				writeAnthropicCompatResponsesStreamFailure(c, state, clientToolRestorer, failure)
			})
		}
		if stream.clientDisconnected {
			return resultWithUsage(), nil
		}
		if finalEvents := apicompat.FinalizeAnthropicResponsesStream(state); len(finalEvents) > 0 {
			for _, evt := range finalEvents {
				sse, err := apicompat.ResponsesEventToSSE(evt)
				if err != nil {
					continue
				}
				out := reverseToolNamesIfPresentString(c, sse)
				fmt.Fprint(c.Writer, out) //nolint:errcheck
			}
			c.Writer.Flush()
		}
		return resultWithUsage(), nil
	}

	// Read Anthropic SSE events
	// FORK-ANCHOR: forward-as-responses-frame-accumulator（二开：流式路径同样按完整 SSE 帧累积，
	// 补回帧 event 名与 data-only 帧；payload 缺 type 时用帧 event 名回填）
	frames := &anthropicSSEFrameAccumulator{}
	handleFrame := func(eventType, payload string) bool {
		if payload == "" {
			return true
		}
		if strings.TrimSpace(payload) == "[DONE]" {
			stream.markTerminal()
			return false
		}

		var restored [2][]byte
		n := 1
		if toolNameRestorer == nil {
			restored[0] = streamEventBytes(payload)
		} else {
			n = toolNameRestorer.restoreInto(streamEventBytes(payload), &restored)
		}
		for _, restoredPayload := range restored[:n] {
			var event apicompat.AnthropicStreamEvent
			if err := json.Unmarshal(restoredPayload, &event); err != nil {
				logger.L().Warn("forward_as_responses stream: failed to parse event",
					zap.Error(err),
					zap.String("request_id", requestID),
					zap.String("event_type", eventType),
				)
				continue
			}
			// FORK-ANCHOR: forward-as-responses-frame-accumulator（二开：payload 缺 type 时用帧 event 名回填）
			if event.Type == "" {
				event.Type = eventType
			}

			observer.ObserveAnthropic(restoredPayload)
			// refusal 标记与观测一致地作用于工具名还原后的帧：还原只改写 content_block_delta
			// 的 text/partial_json 文本，不触碰 stop_reason/stop_details，检测结论不变，打标
			// Body 记录的也是客户端实际收到的内容；上游同样在还原循环内对还原后的 payload 打标。
			// 第三参按 []byte 签名直传字节切片，不做 string 转换。
			MarkClaudeRefusalPayload(c, "", restoredPayload, &usage)
			stream.observe(&event, string(restoredPayload))
			if stream.upstreamErrType != "" {
				return false
			}
			processEvent(&event)
		}
		return stream.upstreamErrType == ""
	}

	for {
		line, ok := stream.nextLine()
		if !ok {
			break
		}
		if eventType, payload, isFrame := frames.addLine(line); isFrame {
			if !handleFrame(eventType, payload) {
				break
			}
		}
	}
	// 帧尾没有空行收尾时释放最后一个帧。
	// FORK-ANCHOR: forward-as-responses-frame-accumulator（二开：帧尾 flush 不能因 sawTerminal 提前置位而跳过——
	// message_delta 的 stop_reason 会先置 sawTerminal，此时末尾 message_stop 帧还在累积器里，跳过 flush 会让
	// 终态由 finalizeStream 合成并绕过 clientToolRestorer，工具名与 call_id 还原失效。累积器为空时 flush 无输出。）
	if stream.upstreamErrType == "" {
		if eventType, payload, isFrame := frames.flush(); isFrame {
			handleFrame(eventType, payload)
		}
	}

	flushToolNameCarry(c, c.Writer.Size() != writerSizeBeforeStream, toolNameRestorer, processEvent)
	if stream.upstreamErrPayload != "" {
		MarkClaudeSafeguardError(c, "", http.StatusOK, []byte(stream.upstreamErrPayload), &usage)
	}
	return finalizeStream()
}

// appendRawJSON appends a JSON fragment string to existing raw JSON.
func appendRawJSON(existing json.RawMessage, fragment string) json.RawMessage {
	// Anthropic initializes tool_use.input to {} in content_block_start, then
	// streams the actual input through input_json_delta events. Treat that empty
	// object as a placeholder instead of prefixing it to the streamed JSON.
	var existingObject map[string]json.RawMessage
	isEmptyObject := json.Unmarshal(existing, &existingObject) == nil && existingObject != nil && len(existingObject) == 0
	if len(existing) == 0 || isEmptyObject {
		return json.RawMessage(fragment)
	}
	return json.RawMessage(string(existing) + fragment)
}

// FORK-ANCHOR: responses-anthropic-buffered-tool-seed（二开：非流式缓冲组装复用流式转换器的
// 种子规则——content_block_start 内联 input 只在没有 input_json_delta 时采用，有 delta 时
// 以 delta 为准，避免把两份完整 JSON 字符串拼接成非法 arguments）
// anthropicBufferedToolInputs 记录非流式缓冲组装中每个 content block 的
// content_block_start 内联 input 种子与是否收到过 input_json_delta。
type anthropicBufferedToolInputs struct {
	seed    json.RawMessage
	sawJSON bool
}

// applyAnthropicBufferedInputDelta 把非流式的 content_block_delta 累加到正在组装的
// Anthropic 响应。与流式转换器一致：有 delta 时丢弃 start 内联种子（deltas 胜出），
// 缺 index 的 delta 在有唯一在开块时回退应用到该块，不再整条丢弃。
//
// FORK-ANCHOR: responses-anthropic-buffered-tool-seed（二开：种子与 delta 二选一，缺 index 的 delta 回退到唯一在开块）
// FORK-ANCHOR: responses-anthropic-buffered-tool-missing-index（二开：缓冲路径缺 index 的 delta 回退应用到唯一在开块）
func applyAnthropicBufferedInputDelta(
	finalResp *apicompat.AnthropicResponse,
	inputs map[int]*anthropicBufferedToolInputs,
	event *apicompat.AnthropicStreamEvent,
	fallbackIdx int,
) (handled bool) {
	if finalResp == nil || event == nil || event.Delta == nil {
		return false
	}
	idx := fallbackIdx
	if event.Index != nil {
		idx = *event.Index
	}
	if idx < 0 || idx >= len(finalResp.Content) {
		return false
	}
	switch event.Delta.Type {
	case "text_delta":
		finalResp.Content[idx].Text += event.Delta.Text
	case "thinking_delta":
		finalResp.Content[idx].Thinking += event.Delta.Thinking
	case "signature_delta":
		finalResp.Content[idx].Signature += event.Delta.Signature
	case "input_json_delta":
		tracked := inputs[idx]
		if tracked == nil {
			tracked = &anthropicBufferedToolInputs{}
			inputs[idx] = tracked
		}
		if tracked.sawJSON {
			// 同一块后续分片必须追加在已累计值之后，否则只剩最后一个分片。
			finalResp.Content[idx].Input = appendRawJSON(finalResp.Content[idx].Input, event.Delta.PartialJSON)
		} else {
			tracked.sawJSON = true
			// 有真实 delta 时丢弃 start 内联种子，避免两份完整 JSON 拼接。
			finalResp.Content[idx].Input = json.RawMessage(event.Delta.PartialJSON)
		}
	default:
		// 其他 delta 与缓冲组装无关。
	}
	return true
}

// finalizeAnthropicBufferedToolInputs 在缓冲组装结束后把每个 tool_use 块的
// input 结算成合法 JSON：有 delta 的拼接结果过 RepairResponsesToolArguments；
// 从未收到 delta 的用 content_block_start 内联参数作种子，空则 "{}"。
//
// FORK-ANCHOR: responses-anthropic-buffered-tool-seed（二开：缓冲组装写回前把 arguments 修复成合法 JSON）
func finalizeAnthropicBufferedToolInputs(finalResp *apicompat.AnthropicResponse, inputs map[int]*anthropicBufferedToolInputs) {
	if finalResp == nil {
		return
	}
	for idx := range finalResp.Content {
		block := &finalResp.Content[idx]
		if block.Type != "tool_use" {
			continue
		}
		tracked := inputs[idx]
		if tracked != nil && tracked.sawJSON {
			block.Input = json.RawMessage(apicompat.RepairResponsesToolArguments(string(block.Input)))
			continue
		}
		// 没有 delta：使用 content_block_start 内联 input 作为种子。
		var seed json.RawMessage
		if tracked != nil {
			seed = tracked.seed
		}
		if seed == nil {
			seed = block.Input
		}
		if len(seed) == 0 {
			block.Input = json.RawMessage("{}")
			continue
		}
		block.Input = json.RawMessage(apicompat.RepairResponsesToolArguments(string(seed)))
	}
}

// writeResponsesError writes an error response in OpenAI Responses API format.
// When a slot-wait keepalive has already committed HTTP 200 text/event-stream
// headers, emit a protocol-compliant response.failed SSE frame.
//
// FORK-ANCHOR: responses-error-body-type（二开：Responses 错误体按 {type, code, param, message} 输出，
// type 由状态码映射（4xx 用 invalid_request_error 等，5xx 用 server_error），code 承载细化错误码或 null）
func writeResponsesError(c *gin.Context, statusCode int, code, message string) {
	MarkResponseCommitted(c)
	if gatewaySSEStarted(c) {
		writePreOutputResponsesFailedSSE(c, statusCode, code, message)
		return
	}
	errorType := responsesErrorTypeForStatus(statusCode)
	c.JSON(statusCode, gin.H{
		"error": gin.H{
			"type":    errorType,
			"code":    responsesErrorCodeValue(code, errorType),
			"param":   nil,
			"message": message,
		},
	})
}

// responsesErrorTypeForStatus 把 HTTP 状态码映射成 OpenAI 的 error.type。
func responsesErrorTypeForStatus(statusCode int) string {
	switch statusCode {
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusNotFound:
		return "not_found_error"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return "invalid_request_error"
	default:
		return "server_error"
	}
}

// responsesErrorCodeValue 决定 error.code 的值：传入的 code 若就是错误类别本身
// （历史调用点把 invalid_request_error/server_error 当 code 传），则改写到 type，
// code 置 null；否则保留细化错误码。
func responsesErrorCodeValue(code, errorType string) any {
	switch code {
	case "invalid_request_error", "authentication_error", "permission_error",
		"not_found_error", "rate_limit_error", "server_error":
		return nil
	}
	if code == "" {
		return nil
	}
	return code
}

// mapUpstreamStatusCode maps upstream HTTP status codes to appropriate client-facing codes.
func mapUpstreamStatusCode(code int) int {
	if code >= 500 {
		return http.StatusBadGateway
	}
	return code
}

// mapCompatClientError maps a non-failover upstream error to the client-facing
// status and message for the Chat Completions and Responses compatibility
// entrypoints.
//
// Statuses that describe the caller's own request (400/404/413/422) keep their
// status and sanitized upstream message. Every other status - notably 410 Gone
// from a migrated upstream base URL - is an account/upstream-level condition:
// it is collapsed into a generic 502 so these entrypoints match /v1/messages
// and do not expose upstream migration hints.
func mapCompatClientError(statusCode int, upstreamMessage string) (int, string) {
	switch statusCode {
	case http.StatusBadRequest, http.StatusNotFound,
		http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return statusCode, upstreamMessage
	default:
		return http.StatusBadGateway, "Upstream request failed"
	}
}
