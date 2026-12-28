package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/util/responseheaders"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"go.uber.org/zap"
)

// openaiCCRawAllowedHeaders 是 CC 直转路径专用的客户端 header 透传白名单。
//
// **关键**：不能复用 openaiAllowedHeaders——后者含 Codex 客户端专属 header
// （originator / session_id / x-codex-turn-state / x-codex-turn-metadata / conversation_id），
// 这些在 ChatGPT OAuth 上游是必需的，但透传给 DeepSeek/Kimi/GLM 等第三方
// OpenAI 兼容上游会造成：
//   - 完全忽略（多数友好厂商）——隐性污染上游统计
//   - 400 "unknown parameter"（严格上游）——可见错误
//
// 这里仅放行通用 HTTP header；content-type / authorization / accept 由上下文
// 显式设置，不依赖透传。
//
// 参见决策记录：
// pensieve/short-term/maxims/dont-reuse-shared-headers-whitelist-across-different-upstream-trust-domains
var openaiCCRawAllowedHeaders = map[string]bool{
	"accept-language": true,
	"user-agent":      true,
}

// forwardAsRawChatCompletions 直转客户端的 Chat Completions 请求到上游
// `{base_url}/v1/chat/completions`，**不**做 CC↔Responses 协议转换。
//
// 适用场景：account.platform=openai && account.type=apikey && 上游已被探测确认
// 不支持 /v1/responses 端点（如 GLM/Qwen 等第三方 OpenAI 兼容上游）；CN 供应商
// 固定 chat_completions 协议也走此路径。
//
// 与 ForwardAsChatCompletions 的关键差异：
//
//   - 不调用 apicompat.ChatCompletionsToResponses，body 仅做模型 ID 改写
//   - 上游 URL 拼到 /v1/chat/completions 而非 /v1/responses
//   - 流式响应 SSE 直接透传给客户端（上游 chunk 已是 CC 格式）
//   - 非流式响应 JSON 直接透传，仅按需提取 usage
//   - 不应用 codex OAuth transform（APIKey 路径无 OAuth）
//   - 不注入 prompt_cache_key（OAuth 专属机制）
//
// 调用入口：openai_gateway_chat_completions.go::ForwardAsChatCompletions
// 在函数顶部按 openai_compat.ShouldUseResponsesAPI 分流。
func (s *OpenAIGatewayService) forwardAsRawChatCompletions(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	defaultMappedModel string,
) (*OpenAIForwardResult, error) {
	return s.forwardAsRawChatCompletionsWithStartTime(ctx, c, account, body, defaultMappedModel, time.Now())
}

func (s *OpenAIGatewayService) forwardAsRawChatCompletionsWithStartTime(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	defaultMappedModel string,
	startTime time.Time,
) (*OpenAIForwardResult, error) {
	if diagnosticRequestedReasoningEffortFromContext(ctx) == nil {
		ctx = WithRawRequestedReasoningEffort(ctx, body)
	}

	// 1. Parse minimal fields needed for routing/billing
	originalModel := gjson.GetBytes(body, "model").String()
	if originalModel == "" {
		writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", "model is required")
		return nil, fmt.Errorf("missing model in request")
	}
	clientStream := gjson.GetBytes(body, "stream").Bool()

	// 2. Resolve model mapping (same as ForwardAsChatCompletions)
	billingModel := resolveOpenAIForwardModel(account, originalModel, defaultMappedModel)
	upstreamModel := normalizeOpenAIModelForUpstream(account, billingModel)
	if err := validateGPT61CompatRequest(body, upstreamModel); err != nil {
		writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, err
	}
	SetOpsUpstreamModel(c, upstreamModel)
	grokCacheIdentity := ""
	if account.Platform == PlatformGrok {
		// Resolve before image bridging or other body rewrites so the fallback is
		// anchored to the client's stable conversation prefix.
		grokCacheIdentity = resolveGrokCacheIdentity(c, body, "", upstreamModel)
	}
	if openai.RequiresResponsesForToolCalls(upstreamModel) && (len(gjson.GetBytes(body, "tools").Array()) > 0 || len(gjson.GetBytes(body, "functions").Array()) > 0) {
		// FORK-ANCHOR: model-requires-responses-failover-cc
		// 当前账号只有 Chat Completions 端点，但该模型带工具时只能走 Responses。
		// 池里可能还有 Responses 账号，因此按可切换账号的错误返回而不是直接 400；
		// 切换耗尽后由 handler 用同一段文案回写客户端。
		return nil, newModelRequiresResponsesFailoverError(fmt.Sprintf("%s requires Responses for tool calls; this account only supports Chat Completions", normalizeKnownOpenAICodexModel(upstreamModel)))
	}
	if openai.IsGPT6SolOrLunaModelSpelling(upstreamModel) && (len(gjson.GetBytes(body, "tools").Array()) > 0 || len(gjson.GetBytes(body, "functions").Array()) > 0) && gjson.GetBytes(body, "reasoning_effort").String() != "none" {
		msg := fmt.Sprintf("%s requires Responses for tool calls with reasoning; this account only supports Chat Completions. Use reasoning_effort=none or a Responses-capable account", upstreamModel)
		return nil, newModelRequiresResponsesFailoverError(msg)
	}
	// 3. Rewrite model in body (no protocol conversion)
	upstreamBody := body
	if upstreamModel != originalModel {
		upstreamBody = ReplaceModelInBody(body, upstreamModel)
	}
	if normalizedBody, normalized := NormalizeGLMOpenAIReasoningEffort(upstreamBody, upstreamModel); normalized {
		upstreamBody = normalizedBody
	}
	if cappedBody, changed, policyErr := enforceOpenAIGPT63PersistentCeilingFromContext(ctx, account, upstreamModel, upstreamBody); policyErr != nil {
		if IsReasoningEffortPolicyDenied(policyErr) {
			MarkOpsClientBusinessLimited(c, OpsClientBusinessLimitedReasonLocalPolicyDenied)
			writeChatCompletionsError(c, http.StatusForbidden, "permission_error", policyErr.Error())
		}
		return nil, policyErr
	} else if changed {
		upstreamBody = cappedBody
	}

	// 4. Apply OpenAI fast policy on the CC body
	if openai.GPT63ModelID(upstreamModel) != "" {
		normalized, _, err := normalizeGPT6ResponsesSampling(upstreamBody, upstreamModel)
		if err != nil {
			return nil, err
		}
		upstreamBody = normalized
	}
	updatedBody, policyErr := s.applyOpenAIFastPolicyToBody(ctx, account, upstreamModel, upstreamBody)
	if policyErr != nil {
		var blocked *OpenAIFastBlockedError
		if errors.As(policyErr, &blocked) {
			MarkOpsClientBusinessLimited(c, OpsClientBusinessLimitedReasonLocalPolicyDenied)
			writeChatCompletionsError(c, http.StatusForbidden, "permission_error", blocked.Message)
		}
		return nil, policyErr
	}
	upstreamBody = updatedBody
	// Keep the final outbound tier separate from the observed response tier so
	// usage recording can apply the selected credential's response contract.
	serviceTier := extractOpenAIServiceTierFromBody(upstreamBody)
	if account.Platform == PlatformGrok {
		strippedBody, stripErr := stripRedundantGrokChatViewImageTool(upstreamBody)
		if stripErr != nil {
			return nil, fmt.Errorf("strip redundant Grok Chat view_image tool: %w", stripErr)
		}
		upstreamBody = strippedBody
	}

	// Grok Composer does not accept image_url parts directly, but Grok Build
	// can describe the images first. Bridge only this exact failure mode.
	token, tokenKind, err := s.getRequestCredential(ctx, c, account)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(token) == "" {
		return nil, fmt.Errorf("account %d missing %s credential", account.ID, tokenKind)
	}

	var bridgeUsage OpenAIUsage
	if account.Platform == PlatformGrok {
		bridgedBody, usage, bridged, bridgeErr := s.bridgeGrokComposerImageInputs(ctx, c, account, upstreamBody, token)
		if bridgeErr != nil {
			var failoverErr *UpstreamFailoverError
			if !errors.As(bridgeErr, &failoverErr) && c != nil && c.Writer != nil && !c.Writer.Written() {
				writeChatCompletionsError(c, http.StatusBadGateway, "upstream_error", bridgeErr.Error())
			}
			return nil, bridgeErr
		}
		if bridged {
			upstreamBody = bridgedBody
			addOpenAIUsage(&bridgeUsage, usage)
		}
	}

	if clientStream {
		var usageErr error
		upstreamBody, usageErr = ensureOpenAIChatStreamUsage(upstreamBody)
		if usageErr != nil {
			return nil, fmt.Errorf("enable stream usage: %w", usageErr)
		}
	}
	if account.Platform == PlatformGrok {
		upstreamBody, err = stripGrokChatPromptCacheKey(upstreamBody)
		if err != nil {
			return nil, fmt.Errorf("remove Responses-only Grok prompt cache key: %w", err)
		}
		upstreamBody, err = normalizeGrokChatReasoningEffort(upstreamBody, upstreamModel)
		if err != nil {
			return nil, fmt.Errorf("normalize Grok chat reasoning effort: %w", err)
		}
		upstreamBody, err = sanitizeGrokUnsupportedFields(upstreamBody)
		if err != nil {
			return nil, fmt.Errorf("sanitize Grok unsupported fields: %w", err)
		}
	}
	upstreamBody = applyRawChatCompletionsReasoningCompatRequest(account, upstreamModel, upstreamBody)
	upstreamBody = clampOllamaCloudUpstreamMaxTokens(account, upstreamBody)

	// Drop explicit prompt-cache hints this Chat Completions upstream rejects.
	// The body still has the client's `messages[]` shape here; the Responses
	// conversion path sanitizes `input[]` instead.
	if account.IsOpenAI() {
		if policy := resolvePromptCacheHintPolicy(account, upstreamModel); policy.stripsHints() {
			sanitizedBody, report, sanitizeErr := sanitizePromptCacheHints(upstreamBody, policy)
			if sanitizeErr != nil {
				return nil, fmt.Errorf("sanitize prompt cache hints: %w", sanitizeErr)
			}
			if report.changed() {
				upstreamBody = sanitizedBody
				logger.L().Debug("openai chat_completions raw: stripped unsupported prompt cache hints",
					zap.Int64("account_id", account.ID),
					zap.String("upstream_model", upstreamModel),
					zap.Int("prompt_cache_breakpoints", report.Breakpoints),
					zap.Bool("prompt_cache_options", report.Options),
				)
			}
		}
	}

	logger.L().Debug("openai chat_completions raw: forwarding without protocol conversion",
		zap.Int64("account_id", account.ID),
		zap.String("original_model", originalModel),
		zap.String("billing_model", billingModel),
		zap.String("upstream_model", upstreamModel),
		zap.Bool("stream", clientStream),
	)

	// 5. Build and send upstream request via the shared CC pipeline
	targetURL, err := s.rawChatCompletionsURL(account)
	if err != nil {
		return nil, err
	}
	upstreamBody, err = normalizeStrictChatDeveloperRoles(account, targetURL, upstreamBody)
	if err != nil {
		writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, err
	}
	if cappedBody, changed, policyErr := applyFinalOpenAIReasoningEffortCeiling(ctx, account, upstreamBody, upstreamModel); policyErr != nil {
		if IsReasoningEffortPolicyDenied(policyErr) {
			MarkOpsClientBusinessLimited(c, OpsClientBusinessLimitedReasonLocalPolicyDenied)
			writeChatCompletionsError(c, http.StatusForbidden, "permission_error", policyErr.Error())
		}
		return nil, policyErr
	} else if changed {
		upstreamBody = cappedBody
	}
	SetActualOpenAIUpstreamEndpoint(c, grokChatRawEndpoint)
	customUA := account.GetOpenAIUserAgent()
	if customUA == "" && account.IsGrokOAuth() {
		customUA = defaultGrokUpstreamUserAgent()
	}
	// FORK-ANCHOR: cc-raw-thinking-effort-mode-before-billing（二开：聚合中转账号的
	// thinking_effort_mode 改写要在计费档位提取之前生效，off 时计费档位为空、passthrough
	// 时按客户端原始档位计费，与出站请求一致）
	if rewritten, changed := ApplyThinkingEffortModeFromContext(ctx, account, upstreamBody, "reasoning_effort"); changed {
		upstreamBody = rewritten
	}
	// Record the final provider-normalized effort, so usage and pricing match
	// the outbound request (for example GLM xhigh is forwarded as max).
	reasoningEffort := extractOpenAIReasoningEffortFromBody(upstreamBody, upstreamModel, billingModel, originalModel)
	reasoningEffort = ApplyThinkingEnabledFallback(reasoningEffort, upstreamBody, upstreamModel)
	resp, err := s.sendCCUpstreamRequest(ctx, c, account, targetURL, upstreamBody, clientStream, token, customUA, grokCacheIdentity)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	// 7. Handle error response with failover
	if resp.StatusCode >= 400 {
		respBody, upstreamMsg := s.readOpenAIUpstreamError(resp)
		if account.Platform == PlatformGrok {
			kind := "http_error"
			if s.shouldFailoverGrokUpstreamError(resp.StatusCode, respBody) {
				kind = "failover"
			}
			appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
				ProxyID:            opsUpstreamProxyID(account),
				ProxyName:          opsUpstreamProxyName(account),
				Platform:           account.Platform,
				AccountID:          account.ID,
				AccountName:        account.Name,
				UpstreamStatusCode: resp.StatusCode,
				UpstreamRequestID:  firstNonEmpty(resp.Header.Get("x-request-id"), resp.Header.Get("xai-request-id")),
				Kind:               kind,
				Message:            upstreamMsg,
			})
			s.handleGrokAccountUpstreamError(withGrokTeamRateLimitModel(ctx, upstreamModel), account, resp.StatusCode, resp.Header, respBody)
			if s.shouldFailoverGrokUpstreamError(resp.StatusCode, respBody) {
				retryable, retryDelay, retryDeadline, retryMax := grokSameAccountRetryMetadata(account, resp.StatusCode, respBody)
				return nil, &UpstreamFailoverError{
					StatusCode:               resp.StatusCode,
					ResponseBody:             respBody,
					ResponseHeaders:          resp.Header.Clone(),
					RetryableOnSameAccount:   retryable,
					RequestScopedTransient:   retryable && resp.StatusCode == http.StatusTooManyRequests,
					SameAccountRetryDelay:    retryDelay,
					SameAccountRetryDeadline: retryDeadline,
					SameAccountRetryMax:      retryMax,
				}
			}
			return s.handleChatCompletionsErrorResponse(resp, c, account, billingModel)
		}
		if foErr := s.failoverOpenAIUpstreamHTTPError(ctx, c, account, resp, respBody, upstreamMsg, upstreamModel); foErr != nil {
			return nil, foErr
		}
		return s.handleChatCompletionsErrorResponse(resp, c, account, billingModel)
	}

	if account.Platform == PlatformGrok {
		s.updateGrokUsageFromResponse(withGrokTeamRateLimitModel(ctx, upstreamModel), account, resp.Header, resp.StatusCode)
	}

	// 8. Forward response
	var result *OpenAIForwardResult
	var forwardErr error
	if clientStream {
		result, forwardErr = s.streamRawChatCompletions(c, resp, account, originalModel, billingModel, upstreamModel, reasoningEffort, serviceTier, startTime, len(body))
	} else {
		result, forwardErr = s.bufferRawChatCompletions(c, resp, account, originalModel, billingModel, upstreamModel, reasoningEffort, serviceTier, startTime)
	}
	if result != nil {
		addOpenAIUsage(&result.Usage, bridgeUsage)
		result.UpstreamEndpoint = grokChatRawEndpoint
	}
	return result, forwardErr
}

func (s *OpenAIGatewayService) rawChatCompletionsURL(account *Account) (string, error) {
	if account.Platform == PlatformGrok {
		targetURL, err := buildGrokChatCompletionsURL(account, s.cfg, s.settingService)
		if err != nil {
			return "", fmt.Errorf("invalid grok base_url: %w", err)
		}
		return targetURL, nil
	}

	return s.openAIChatCompletionsTargetURL(account)
}

// streamRawChatCompletions 透传上游 CC SSE 流到客户端，并提取 usage（包括
// 末尾 [DONE] 之前的 chunk 中的 usage 字段，按 OpenAI CC 协议）。
//
// usage 字段仅在客户端请求 stream_options.include_usage=true 时出现于上游响应中。
// 网关会对上游强制打开 include_usage 以保证计费完整，并原样向下游透传 usage，
// 让级联代理或下游计费系统也能拿到完整用量。
func (s *OpenAIGatewayService) streamRawChatCompletions(
	c *gin.Context,
	resp *http.Response,
	account *Account,
	originalModel string,
	billingModel string,
	upstreamModel string,
	reasoningEffort *string,
	serviceTier *string,
	startTime time.Time,
	requestBodyLen int,
) (*OpenAIForwardResult, error) {
	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}
	requestID := resp.Header.Get("x-request-id")
	writeStreamHeaders := s.newStreamHeaderWriter(c, resp.Header)

	var usage OpenAIUsage
	usageSeen := false
	var firstTokenMs *int
	clientDisconnected := false
	clientOutputStarted := false
	flushPending := false
	flushToClient := func() {
		if flushPending && !clientDisconnected && clientOutputStarted {
			c.Writer.Flush()
		}
		flushPending = false
	}
	// 读间隔上限：上游返回 200 后挂住 SSE（不发数据也不断连）时结束读取。
	// 启用时由行泵 goroutine 读上游，flush 改在本 goroutine 的读循环里做，
	// 不能再挂在上游 Read 上（否则与写客户端并发）。
	streamInterval := anthropicNativeStreamInterval(s.cfg)
	var upstreamBody io.Reader = &flushBeforeUpstreamRead{r: resp.Body, flush: flushToClient}
	if streamInterval > 0 {
		upstreamBody = resp.Body
	}
	scanner := s.newUpstreamSSEScanner(upstreamBody)
	pendingLines := make([]string, 0, 8)
	refusalDetector := newOpenAIChatSilentRefusalDetector(requestBodyLen)
	var terminal openAIRawStreamTerminalState
	var streamError error
	// FORK-ANCHOR: cc-raw-stream-error-ops-dedupe（二开：流内错误事件只在 handleLine 记一次 ops，
	// 收尾 streamFailure 分支不重复记录）
	streamErrorRecorded := false
	var eventType string
	var streamFailure *ccStreamUpstreamError
	// FORK-ANCHOR: cc-raw-stream-error-event-type（二开：记录触发 streamFailure 的 SSE event 行名，
	// 收尾分支与 handleLine 的事件分类口径保持一致）
	streamFailureEventType := ""
	var malformedChunkErr error
	hasModelOutput := false

	writeLine := func(line string) {
		if clientDisconnected {
			return
		}
		if !clientOutputStarted && (!hasModelOutput || !refusalDetector.ShouldReleaseClientOutput()) {
			pendingLines = append(pendingLines, line)
			return
		}
		if !clientOutputStarted {
			writeStreamHeaders()
			for _, pending := range pendingLines {
				if _, werr := c.Writer.WriteString(pending + "\n"); werr != nil {
					clientDisconnected = true
					logger.L().Debug("openai chat_completions raw: client disconnected, continuing to drain upstream for billing",
						zap.Error(werr),
						zap.String("request_id", requestID),
					)
					return
				}
			}
			pendingLines = pendingLines[:0]
			clientOutputStarted = true
		}
		if _, werr := c.Writer.WriteString(line + "\n"); werr != nil {
			clientDisconnected = true
			logger.L().Debug("openai chat_completions raw: client disconnected, continuing to drain upstream for billing",
				zap.Error(werr),
				zap.String("request_id", requestID),
			)
		}
	}

	transformLine := func(line string) string {
		line = applyRawChatCompletionsReasoningCompatSSELine(account, upstreamModel, line)
		line = stripEmptyChatToolCallIdentityFromSSELine(line)
		// FORK-ANCHOR: cc-raw-invalid-usage-strip（二开：空/不可识别 usage 分片从客户端可见行剔除，
		// 与计费侧 extractCCStreamUsage 同口径，避免覆盖此前有效 usage）
		line = stripInvalidCCStreamUsageFromSSELine(line)
		return s.replaceModelInSSELine(line, upstreamModel, originalModel)
	}
	// FORK-ANCHOR: cc-raw-multiline-transform-on-joined（二开：多行 data 帧拼接完成后对
	// 完整载荷做模型回写、reasoning 归一化与空工具身份剔除，再压成单行 data 写出）
	transformJoinedFrame := func(joined string) (string, string) {
		line := transformLine("data: " + joined)
		payload := joined
		if p, ok := extractOpenAISSEDataLine(line); ok {
			payload = p
		}
		if gjson.Valid(payload) {
			var buf bytes.Buffer
			if err := json.Compact(&buf, []byte(payload)); err == nil {
				payload = buf.String()
				line = "data: " + payload
			}
		}
		return payload, line
	}

	// pendingData/pendingFrameLines 缓存不能单独解析成 JSON 的 data 行及其已变换行：
	// SSE 允许一个事件由多行 data 组成（按 \n 拼接），这类帧要等后续 data 行拼接成功
	// 才算合法；解析结果出来之前不能写出这些行，否则畸形帧会透传给客户端，也无法在
	// 写出前换号。
	var pendingData []string
	var pendingFrameLines []string
	// FORK-ANCHOR: cc-low-pending-frame-cap（二开：pendingData 行数/字节上限与坏帧丢弃策略，
	// 防止上游漏发空行时坏帧无限增长；与回退管线 scanCCStream 的 ccPendingDataMaxLines/
	// ccPendingDataMaxBytes 口径一致。直转多一个 pendingFrameLines（已变换行），丢弃时同步清空。）
	const (
		ccRawPendingDataMaxLines = 64
		ccRawPendingDataMaxBytes = 4 * 1024 * 1024
	)
	pendingDataBytes := func() int {
		size := 0
		for _, line := range pendingData {
			size += len(line) + 1
		}
		return size
	}
	dropPendingFrame := func(reason string) {
		logger.L().Warn("openai chat_completions raw: "+reason,
			zap.String("request_id", requestID),
			zap.Int("pending_lines", len(pendingData)),
		)
		pendingData = pendingData[:0]
		pendingFrameLines = pendingFrameLines[:0]
	}

	// processCompletePayload 处理一条完整的 data 载荷（单行，或拼接后的多行帧）：
	// 识别流内错误、校验形态、累计 usage 与首 token。返回 true 表示读循环应停止。
	processCompletePayload := func(complete string, isErrorEvent bool) bool {
		if failure := parseCCStreamUpstreamError(complete); failure != nil {
			streamFailure = failure
			streamFailureEventType = eventType
			// FORK-ANCHOR: cc-raw-stream-error-safety-mark（二开：流内错误帧同样留安全事件证据，
			// 与 C→R 路径口径一致）
			MarkOpenAIUpstreamSafetyEvent(c, http.StatusOK, failure.Payload, requestID)
			return true
		}
		// FORK-ANCHOR: cc-raw-stream-response-shape-validation（二开：C→C 流式 chunk 形态非法时停止透传并按上游响应非法处理）
		if complete != "[DONE]" && !isErrorEvent {
			if shapeErr := validateRawChatCompletionsStreamChunk([]byte(complete)); shapeErr != nil {
				malformedChunkErr = fmt.Errorf("%w: %v", ErrOpenAIUpstreamStreamInvalidChunk, shapeErr)
				upstreamEndpoint := GetActualOpenAIUpstreamEndpoint(c)
				if upstreamEndpoint == "" {
					upstreamEndpoint = "/v1/chat/completions"
				}
				// FORK-ANCHOR: cc-raw-nil-guard（二开：account 可能为 nil，日志取 ID 前判空）
				accountID := int64(0)
				if account != nil {
					accountID = account.ID
				}
				logger.L().Warn("openai chat_completions raw: upstream stream chunk malformed",
					zap.Error(shapeErr),
					zap.String("request_id", firstNonEmpty(requestID, resp.Header.Get("xai-request-id"))),
					zap.String("upstream_model", upstreamModel),
					zap.String("upstream_endpoint", upstreamEndpoint),
					zap.Int64("account_id", accountID),
				)
				return true
			}
		}
		hasModelOutput = hasModelOutput || ccPayloadHasModelOutput(complete)
		terminal.ObserveDataLine(complete)
		if complete != "[DONE]" {
			observer.ObserveOpenAI([]byte(complete), strings.TrimSpace(gjson.Get(complete, "type").String()))
			MarkOpenAIUpstreamSafetyEvent(c, http.StatusOK, []byte(complete), requestID)
			usageOnlyChunk := isOpenAIChatUsageOnlyStreamChunk(complete)
			if u := extractCCStreamUsage(complete); u != nil {
				usage = *u
				usageSeen = true
			}
			if firstTokenMs == nil && !usageOnlyChunk && hasModelOutput {
				elapsed := int(time.Since(startTime).Milliseconds())
				firstTokenMs = &elapsed
			}
		}
		return false
	}

	// FORK-ANCHOR: cc-raw-stream-multiline-frame（二开：单行 data 解析失败先缓存，等后续 data
	// 行拼接成完整帧再判定；循环体抽成 handleLine，让帧累积逻辑与上游的读间隔行泵共用。）
	var rawStreamFailoverErr error
	handleLine := func(line string) (stop bool) {
		if name, ok := extractOpenAISSEEventLine(line); ok {
			eventType = name
		}
		transformed := transformLine(line)
		blank := line == ""
		if payload, ok := extractOpenAISSEDataLine(line); ok {
			trimmedPayload := strings.TrimSpace(payload)
			if trimmedPayload == "" {
				// FORK-ANCHOR: cc-raw-empty-data-line-ignored（二开：SSE 合法的空 data 事件直接跳过，
				// 不再判为畸形 chunk 触发换号/流错误，与 scanCCStream 对齐）
				flushPending = true
				return false
			}
			payloadBytes := []byte(payload)
			payloadType := strings.TrimSpace(gjson.Get(payload, "type").String())
			// FORK-ANCHOR: cc-raw-stream-response-shape-validation（二开：标记错误事件，畸形 chunk 校验对其放行）
			isErrorEvent := gjson.Get(payload, "error").IsObject() || payloadType == "response.failed" || eventType == "error" || eventType == "response.failed"
			if isErrorEvent {
				message := extractOpenAISSEErrorMessage(payloadBytes)
				shouldFailover := openAIStreamErrorEventShouldFailover(account, payloadBytes, message)
				if payloadType == "response.failed" || eventType == "response.failed" {
					shouldFailover = openAIStreamFailedEventShouldFailover(account, payloadBytes, message)
				}
				if !clientOutputStarted && !clientDisconnected && shouldFailover {
					rawStreamFailoverErr = s.newOpenAIStreamFailoverErrorWithModel(c, account, false, requestID, payloadBytes, message, upstreamModel, resp.Header)
					return true
				}
				message = s.recordOpenAIStreamUpstreamError(c, account, false, requestID, "http_error", payloadBytes, message)
				streamErrorRecorded = true
				streamError = fmt.Errorf("upstream response failed: %s", message)
				// Discard the buffered preamble, but preserve the raw error event.
				if !clientOutputStarted {
					pendingLines = pendingLines[:0]
					if eventType != "" {
						pendingLines = append(pendingLines, "event: "+eventType)
					}
				}
				refusalDetector.sawError = true
			}
			// Event names alone must not release a preamble before the error
			// payload has been classified for failover.
			// FORK-ANCHOR: cc-raw-multiline-transform-on-joined（二开：静默拒绝观察也使用变换后的
			// 载荷，让 Ollama thinking→reasoning_content 归一化与模型回写对观察逻辑可见）
			transformedPayload := trimmedPayload
			if p, ok := extractOpenAISSEDataLine(transformed); ok && strings.TrimSpace(p) != "" {
				transformedPayload = strings.TrimSpace(p)
			}
			refusalDetector.ObservePayload([]byte(transformedPayload))

			stop := false
			switch {
			case trimmedPayload == "[DONE]" || isErrorEvent:
				if len(pendingData) > 0 {
					joined := strings.Join(pendingData, "\n")
					pendingData = pendingData[:0]
					pendingFrameLines = pendingFrameLines[:0]
					joinedPayload, joinedLine := transformJoinedFrame(joined)
					refusalDetector.ObservePayload([]byte(joinedPayload))
					stop = processCompletePayload(joined, false)
					if !stop {
						writeLine(joinedLine)
					}
				}
				if !stop {
					stop = processCompletePayload(trimmedPayload, isErrorEvent)
				}
				if !stop {
					writeLine(transformed)
				}
				// FORK-ANCHOR: cc-low-done-stops-reading（二开：[DONE] 是 CC 协议的最后哨兵，处理完即停止
				// 读循环，不再等上游关连接或读间隔超时，[DONE] 后的尾随畸形行也不会再把已完成的流
				// 判成畸形 chunk；补写事件结束空行保证客户端 SSE 事件完整终止；与回退管线
				// scanCCStream 在 [DONE] 处停止的行为一致）
				if trimmedPayload == "[DONE]" && !stop {
					writeLine("")
					flushPending = true
					return true
				}
			case len(pendingData) > 0:
				// FORK-ANCHOR: cc-low-multiline-preserve-payload（二开：多行 data 拼接保留原始字节，
				// trimmed 副本只用于判空与 [DONE] 判定，避免行边界空白被 TrimSpace 改写；与回退管线
				// scanCCStream 口径一致）
				pendingData = append(pendingData, payload)
				pendingFrameLines = append(pendingFrameLines, transformed)
				joined := strings.Join(pendingData, "\n")
				if validateRawChatCompletionsStreamChunk([]byte(joined)) == nil {
					pendingData = pendingData[:0]
					pendingFrameLines = pendingFrameLines[:0]
					joinedPayload, joinedLine := transformJoinedFrame(joined)
					refusalDetector.ObservePayload([]byte(joinedPayload))
					stop = processCompletePayload(joined, false)
					if !stop {
						writeLine(joinedLine)
					}
				} else if validateRawChatCompletionsStreamChunk([]byte(transformedPayload)) == nil {
					// FORK-ANCHOR: cc-low-pending-bad-frame-recovery（二开：拼接仍失败时先尝试把当前行
					// 当独立帧解析，坏行后漏发空行也能恢复后续正常 chunk；坏累积帧丢弃并记 warn）
					dropPendingFrame("dropping unparseable pending chat stream frame")
					stop = processCompletePayload(trimmedPayload, false)
					if !stop {
						writeLine(transformed)
					}
				} else if len(pendingData) > ccRawPendingDataMaxLines || pendingDataBytes() > ccRawPendingDataMaxBytes {
					// FORK-ANCHOR: cc-low-pending-frame-cap（二开：当前行单独也解析失败时保留累积，
					// 但超过行数/字节上限即丢弃，避免无空行时无限增长；与回退管线 scanCCStream 一致）
					dropPendingFrame("dropping oversized pending chat stream frame")
				}
			default:
				if validateRawChatCompletionsStreamChunk([]byte(transformedPayload)) == nil {
					stop = processCompletePayload(trimmedPayload, false)
					if !stop {
						writeLine(transformed)
					}
				} else {
					// 单行解析失败：可能是多行 data 帧的第一行，先缓存；空行、[DONE] 或流结束
					// 时再判非法。
					// FORK-ANCHOR: cc-low-multiline-preserve-payload（二开：拼接保留原始字节，见上方案例）
					pendingData = append(pendingData, payload)
					pendingFrameLines = append(pendingFrameLines, transformed)
					// FORK-ANCHOR: cc-low-pending-frame-cap（二开：单行即超限时直接丢弃，避免巨行常驻 pendingData）
					if len(pendingData) > ccRawPendingDataMaxLines || pendingDataBytes() > ccRawPendingDataMaxBytes {
						dropPendingFrame("dropping oversized pending chat stream frame")
					}
				}
			}
			if stop {
				return true
			}
			flushPending = true
			if streamError != nil {
				writeLine("")
				return true
			}
			return false
		}
		if blank && len(pendingData) > 0 {
			joined := strings.Join(pendingData, "\n")
			pendingData = pendingData[:0]
			pendingFrameLines = pendingFrameLines[:0]
			joinedPayload, joinedLine := transformJoinedFrame(joined)
			refusalDetector.ObservePayload([]byte(joinedPayload))
			if processCompletePayload(joined, false) {
				return true
			}
			writeLine(joinedLine)
		} else if len(pendingFrameLines) > 0 {
			// 未解析出结果的帧里夹着的非 data 行（event 行、注释行等）：保持顺序随帧处理。
			pendingFrameLines = append(pendingFrameLines, transformed)
			flushPending = true
			return false
		}
		writeLine(transformed)
		// 不逐行 flush：scanner 下次向上游读取前统一 flush（见 flushBeforeUpstreamRead）。
		flushPending = true
		if streamError != nil {
			writeLine("")
			return true
		}
		if blank {
			eventType = ""
		}
		return false
	}

	var scanErr error
	if streamInterval <= 0 {
		for scanner.Scan() {
			if handleLine(scanner.Text()) {
				break
			}
		}
		scanErr = scanner.Err()
	} else {
		pump := newAnthropicNativeLinePump(scanner, streamInterval, s.cfg)
		defer pump.stop()
		for {
			line, rerr := pump.next()
			if rerr != nil {
				if !errors.Is(rerr, io.EOF) {
					scanErr = rerr
				}
				break
			}
			if handleLine(line) {
				break
			}
			// 已到达的行处理完、即将等待上游时统一 flush，语义同 flushBeforeUpstreamRead。
			if len(pump.events) == 0 {
				flushToClient()
			}
		}
	}
	if rawStreamFailoverErr != nil {
		return nil, rawStreamFailoverErr
	}
	// 流结束时收尾残留的多行 data 帧：拼接成功按正常 chunk 处理并写出，仍非法按畸形处理。
	if len(pendingData) > 0 {
		joined := strings.Join(pendingData, "\n")
		pendingData = pendingData[:0]
		pendingFrameLines = pendingFrameLines[:0]
		joinedPayload, joinedLine := transformJoinedFrame(joined)
		refusalDetector.ObservePayload([]byte(joinedPayload))
		if !processCompletePayload(joined, false) {
			writeLine(joinedLine)
		}
	}
	flushToClient()

	if errors.Is(scanErr, errAnthropicNativeStreamIdle) {
		// 关闭上游连接，解除泵 goroutine 阻塞的读并归还连接池位。
		_ = resp.Body.Close()
		if terminal.Terminated() {
			// 终止信号已到、只是上游未关连接：按正常收流处理。
			scanErr = nil
		} else if !clientDisconnected {
			logger.L().Warn("openai chat_completions raw: data interval timeout",
				zap.String("request_id", requestID),
				zap.String("model", originalModel),
				zap.Duration("interval", streamInterval),
			)
			// FORK-ANCHOR: cc-raw-nil-guard（二开：c 可能为 nil，判空后再取 Request）
			if s.rateLimitService != nil && c != nil && c.Request != nil {
				s.rateLimitService.HandleStreamTimeout(c.Request.Context(), account, originalModel)
			}
		}
	}

	resultWithUsage := func() *OpenAIForwardResult {
		return &OpenAIForwardResult{
			RequestID:                     requestID,
			UpstreamHeaders:               resp.Header,
			Usage:                         usage,
			Model:                         originalModel,
			BillingModel:                  billingModel,
			UpstreamModel:                 upstreamModel,
			UpstreamResponseModel:         observedUpstreamResponseModel(c),
			UpstreamResponseModelConflict: observedUpstreamResponseModelConflict(c),
			UpstreamResponseServiceTier:   observedUpstreamResponseServiceTier(c),
			ReasoningEffort:               reasoningEffort,
			ServiceTier:                   resolvedOpenAIUpstreamServiceTier(c, serviceTier),
			Stream:                        true,
			Duration:                      time.Since(startTime),
			FirstTokenMs:                  firstTokenMs,
			ImageCountUnmeasured:          true,
		}
	}

	if malformedChunkErr != nil {
		// FORK-ANCHOR: cc-raw-stream-response-shape-validation（二开：畸形 chunk 未写出时走 failover，已写出时按流错误返回）
		if !clientOutputStarted && !clientDisconnected {
			return nil, newOpenAIRawStreamInvalidChunkFailoverError(c, account, requestID, malformedChunkErr)
		}
		recordOpenAIRawStreamInvalidChunk(c, account, requestID, malformedChunkErr, "http_error")
		return resultWithUsage(), newOpenAIUpstreamStreamReadError(malformedChunkErr)
	}

	if streamFailure != nil {
		// FORK-ANCHOR: cc-raw-stream-error-classification-consistent（二开：收尾的 streamFailure 分支与
		// handleLine 的事件分类口径保持一致；此前只走窄判定，content_policy_violation、invalid_prompt、
		// 非账号级 403 等确定性错误在未输出时仍会跨账号换号重放）
		// 只有可换号的错误才在「还没给客户端任何内容」时换号；invalid_request、
		// 上下文超限这类确定性错误换号只会把请求在整池账号上重放一遍。
		// 403 与事件分类口径对齐：仅账号级/凭据信号才换号，请求级权限拒绝不重放。
		shouldFailover := !ccStreamErrorIsDeterministic(streamFailure.Payload, streamFailure.Message)
		// FORK-ANCHOR: cc01-finish-response-failed-event-type
		// response.failed 事件的收尾判定与 handleLine 对齐：改用 openAIStreamFailedEvent
		// 专用判定，避免同一个事件在循环内判成"可换号"、收尾又判成"不可换号"（或反之）。
		// 窄判定（ccStreamErrorIsDeterministic）保留给其余事件。
		streamFailurePayloadType := strings.TrimSpace(gjson.GetBytes(streamFailure.Payload, "type").String())
		if streamFailurePayloadType == "response.failed" || strings.TrimSpace(streamFailureEventType) == "response.failed" {
			shouldFailover = openAIStreamFailedEventShouldFailover(account, streamFailure.Payload, streamFailure.Message)
		}
		if shouldFailover &&
			openAIStreamFailedEventSemanticStatus(account, streamFailure.Payload, streamFailure.Message) == http.StatusForbidden &&
			!openAIStream403AccountFailure(streamFailure.Payload, streamFailure.Message) {
			shouldFailover = false
		}
		if !clientOutputStarted && !clientDisconnected && shouldFailover {
			return nil, s.newOpenAIStreamFailoverErrorWithModel(c, account, false, requestID, streamFailure.Payload, streamFailure.Message, upstreamModel, resp.Header)
		}
		if !streamErrorRecorded {
			s.recordOpenAIStreamUpstreamError(c, account, false, requestID, "http_error", streamFailure.Payload, streamFailure.Message)
		}
		// 错误帧在循环里 break 掉了、还没写给客户端，这里补写；只写错误帧不补 [DONE]：
		// 客户端会把 [DONE] 当成正常收尾，误把半截回答当成功（二开原有语义）。
		// FORK-ANCHOR: cc-raw-stream-error-headers-and-event（二开：写出错误帧前先写 SSE 响应头，
		// 保留 event: error 行，并把多行 payload 规范为多条 data: 行）
		if !clientDisconnected {
			writeStreamHeaders()
			// FORK-ANCHOR: cc-raw-stream-error-preamble-parity（二开：未输出时与单行错误帧口径一致，
			// 丢弃缓存 preamble 只保留错误事件行，不再把前导帧写给客户端）
			if !clientOutputStarted {
				pendingLines = pendingLines[:0]
				if strings.TrimSpace(streamFailureEventType) != "" {
					pendingLines = append(pendingLines, "event: "+strings.TrimSpace(streamFailureEventType))
				}
			}
			for _, pending := range pendingLines {
				_, _ = fmt.Fprintln(c.Writer, pending)
			}
			for _, part := range strings.Split(string(streamFailure.Payload), "\n") {
				_, _ = fmt.Fprintf(c.Writer, "data: %s\n", part)
			}
			_, _ = fmt.Fprint(c.Writer, "\n")
			c.Writer.Flush()
		}
		return resultWithUsage(), newOpenAIUpstreamStreamReadError(streamFailure)
	}
	if streamError != nil {
		return resultWithUsage(), streamError
	}

	// scanErr 由上面的读循环赋值（行泵路径下是泵返回的错误），此处不再重复取 scanner.Err()。
	if scanErr != nil && !errors.Is(scanErr, context.Canceled) && !errors.Is(scanErr, context.DeadlineExceeded) &&
		!errors.Is(scanErr, errAnthropicNativeStreamIdle) {
		logger.L().Warn("openai chat_completions raw: stream read error",
			zap.Error(scanErr),
			zap.String("request_id", requestID),
		)
	}

	// 客户端取消/断开后上游读失败与上游截断不可区分（取消会连带取消上游请求），
	// 沿用既有语义：按已收到的用量正常收尾计费，不判为上游故障。
	clientAborted := clientDisconnected ||
		errors.Is(scanErr, context.Canceled) ||
		errors.Is(scanErr, context.DeadlineExceeded)

	// 上游在任何终止信号之前结束：连接被 reset（scanErr != nil）或干净 EOF。
	// 两者都不能再记成功——此前统一返回 nil error，把上游截断伪装成
	// `HTTP 200 + usage 0/0`，客户端收到半截回答且 Ops 侧完全无感。
	if !clientAborted && terminal.IsTruncated(clientOutputStarted) {
		cause := scanErr
		if cause == nil {
			cause = ErrOpenAIUpstreamStreamTruncated
		}
		// FORK-ANCHOR: cc-raw-nil-guard（二开：account 可能为 nil，日志取 ID 前判空）
		truncatedAccountID := int64(0)
		if account != nil {
			truncatedAccountID = account.ID
		}
		logger.L().Warn("openai chat_completions raw: upstream stream truncated before terminal chunk",
			zap.Error(cause),
			zap.String("request_id", requestID),
			zap.Int64("account_id", truncatedAccountID),
			zap.String("upstream_model", upstreamModel),
			zap.Bool("saw_sse_data", terminal.sawDataLine),
			zap.Bool("client_output_started", clientOutputStarted),
		)
		if !clientOutputStarted {
			// 响应头尚未提交：可以透明换号重试，客户端不会看到半截流。
			return nil, newOpenAIRawStreamTruncatedFailoverError(c, account, requestID, cause)
		}
		// 已写出语义字节：无法再 failover，改为带类型的上游错误。handler 会据此
		// 补发 SSE error 帧并把本次请求计入 SLA 失败。
		recordOpenAIRawStreamTruncation(c, account, requestID, cause, "http_error")
		return resultWithUsage(), newOpenAIUpstreamStreamReadError(cause)
	}

	// FORK-ANCHOR: cc-raw-terminal-read-error-flush（二开：已收到终止信号、尚无模型输出时即使随后
	// 读错误结束也要写出缓存的终止帧，避免客户端收到空 200；未收到终止信号仍按截断处理）
	if !clientDisconnected && !clientOutputStarted && (scanErr == nil || terminal.Terminated()) {
		if scanErr == nil && refusalDetector.IsSilentRefusal() {
			return nil, newOpenAISilentRefusalFailoverError(c, account, requestID)
		}
		if scanErr == nil && !hasModelOutput && usage.InputTokens == 0 && usage.OutputTokens == 0 {
			return nil, newOpenAIRawStreamTruncatedFailoverError(c, account, requestID, ErrOpenAIUpstreamStreamTruncated)
		}
		if len(pendingLines) > 0 {
			writeStreamHeaders()
			for _, pending := range pendingLines {
				if _, werr := c.Writer.WriteString(pending + "\n"); werr != nil {
					clientDisconnected = true
					logger.L().Debug("openai chat_completions raw: client disconnected during final flush",
						zap.Error(werr),
						zap.String("request_id", requestID),
					)
					break
				}
			}
			if !clientDisconnected {
				c.Writer.Flush()
				clientOutputStarted = true
			}
		} else if scanErr != nil {
			return resultWithUsage(), newOpenAIUpstreamStreamReadError(scanErr)
		}
	}

	// FORK-ANCHOR: cc-raw-stream-missing-usage-warn（二开：流式响应成功收尾但未返回 usage 时记 warn 日志，仍按 0 计费）
	if !usageSeen {
		var logCtx context.Context
		if c != nil && c.Request != nil {
			logCtx = c.Request.Context()
		}
		upstreamEndpoint := GetActualOpenAIUpstreamEndpoint(c)
		if upstreamEndpoint == "" {
			upstreamEndpoint = "/v1/chat/completions"
		}
		accountID := int64(0)
		if account != nil {
			accountID = account.ID
		}
		logger.FromContext(logCtx).Warn("openai chat_completions raw: upstream stream missing usage",
			zap.String("request_id", firstNonEmpty(requestID, resp.Header.Get("xai-request-id"))),
			zap.String("original_model", originalModel),
			zap.String("upstream_model", upstreamModel),
			zap.String("upstream_endpoint", upstreamEndpoint),
			zap.Int64("account_id", accountID),
		)
	}

	return resultWithUsage(), nil
}

// ensureOpenAIChatStreamUsage 确保 raw Chat Completions 流式请求会让上游返回 usage。
// usage 也会继续向下游透传，支持级联代理和下游计费系统。
func ensureOpenAIChatStreamUsage(body []byte) ([]byte, error) {
	updated, err := sjson.SetBytes(body, "stream_options.include_usage", true)
	if err != nil {
		return body, err
	}
	return updated, nil
}

// FORK-ANCHOR: cc-raw-invalid-usage-strip（二开：直转流式把空/不可识别 usage 分片从客户端可见行剔除）
func stripInvalidCCStreamUsageFromSSELine(line string) string {
	payload, ok := extractOpenAISSEDataLine(line)
	if !ok {
		return line
	}
	trimmed := strings.TrimSpace(payload)
	if trimmed == "" || trimmed == "[DONE]" || !strings.Contains(trimmed, "usage") || !gjson.Valid(trimmed) {
		return line
	}
	usage := gjson.Get(trimmed, "usage")
	if !usage.Exists() || extractCCStreamUsage(trimmed) != nil {
		return line
	}
	updated, err := sjson.Delete(trimmed, "usage")
	if err != nil {
		return line
	}
	prefixLen := len(line) - len(payload)
	if prefixLen < 0 {
		return line
	}
	return line[:prefixLen] + updated
}

func isOpenAIChatUsageOnlyStreamChunk(payload string) bool {
	if strings.TrimSpace(payload) == "" {
		return false
	}
	if !gjson.Get(payload, "usage").Exists() {
		return false
	}
	choices := gjson.Get(payload, "choices")
	return choices.Exists() && choices.IsArray() && len(choices.Array()) == 0
}

// extractCCStreamUsage 从单个 CC 流式 chunk 的 payload 中提取 usage 字段。
// CC 协议中 usage 仅出现在末尾 chunk（且仅当 include_usage 生效时），上游可能
// 在多个 chunk 中重复——保留最近一次有效 usage；空对象或无可识别 token 字段
// 视为缺失返回 nil，不覆盖已采集的有效值。
func extractCCStreamUsage(payload string) *OpenAIUsage {
	usageResult := gjson.Get(payload, "usage")
	if !usageResult.Exists() || !usageResult.IsObject() {
		return nil
	}
	// FORK-ANCHOR: cc-raw-usage-recognizable-fields（二开：流式 usage 空对象或无可识别 token 字段按缺失处理）
	if !ccUsageHasRecognizableTokenFields(usageResult) {
		return nil
	}
	u, ok := openAIUsageFromGJSON(usageResult)
	if !ok {
		return nil
	}
	// FORK-ANCHOR: cc-low-stream-usage-image-gen（二开：流式 usage 合并托管图像生成 tool_usage，
	// 与非流式 extractRawChatCompletionsUsage 的候选路径口径一致，避免流式图片用量少计）
	mergeHostedImageGenToolUsage(gjson.Get(payload, "tool_usage.image_gen"), &u)
	mergeHostedImageGenToolUsage(gjson.Get(payload, "response.tool_usage.image_gen"), &u)
	return &u
}

// ccUsageHasRecognizableTokenFields 判断 usage 对象是否至少包含一个可识别的 token
// 数值字段。空对象或字段名拼错的对象不能算解析成功，否则会静默按 0 计费且不触发
// 缺失告警。
// FORK-ANCHOR: cc-raw-usage-recognizable-fields（二开：usage 可识别 token 字段判定）
func ccUsageHasRecognizableTokenFields(usage gjson.Result) bool {
	if !usage.Exists() || !usage.IsObject() {
		return false
	}
	for _, field := range []string{"prompt_tokens", "input_tokens", "completion_tokens", "output_tokens"} {
		value := usage.Get(field)
		if value.Exists() && value.Type == gjson.Number {
			return true
		}
	}
	return false
}

// extractRawChatCompletionsUsage 提取 C→C 直转非流式响应的 usage。候选路径与
// extractOpenAIUsageFromJSONBytes 保持一致，但额外要求命中的 usage 对象含有可识别
// token 数值字段：空对象或字段名拼错按缺失处理，交给调用方记缺失告警。
// FORK-ANCHOR: cc-raw-usage-recognizable-fields（二开：C→C 非流式 usage 严格提取）
func extractRawChatCompletionsUsage(body []byte) (OpenAIUsage, bool) {
	candidates := []struct {
		usagePath      string
		imageUsagePath string
	}{
		{usagePath: "usage", imageUsagePath: "tool_usage.image_gen"},
		{usagePath: "response.usage", imageUsagePath: "response.tool_usage.image_gen"},
		{usagePath: "data.usage", imageUsagePath: "data.tool_usage.image_gen"},
		{usagePath: "data.response.usage", imageUsagePath: "data.response.tool_usage.image_gen"},
	}
	for _, candidate := range candidates {
		usageValue := gjson.GetBytes(body, candidate.usagePath)
		if !ccUsageHasRecognizableTokenFields(usageValue) {
			continue
		}
		usage, ok := openAIUsageFromGJSON(usageValue)
		if !ok {
			continue
		}
		mergeHostedImageGenToolUsage(gjson.GetBytes(body, candidate.imageUsagePath), &usage)
		return usage, true
	}
	return OpenAIUsage{}, false
}

// validateRawChatCompletionsStreamChunk 校验上游流式 Chat Completions chunk 的基本
// 形态：非终止 data 载荷必须是 JSON 对象，带 choices 数组且元素均为对象；choices
// 为空数组合法（usage-only chunk）。不满足时该 chunk 不能当作成功的流式输出透传。
// FORK-ANCHOR: cc-raw-stream-response-shape-validation（二开：C→C 流式 chunk 缺 choices/非数组/元素非对象按上游响应非法处理）
func validateRawChatCompletionsStreamChunk(payload []byte) error {
	if !gjson.ValidBytes(payload) {
		return errors.New("chunk is not valid JSON")
	}
	root := gjson.ParseBytes(payload)
	if !root.IsObject() {
		return errors.New("chunk is not an object")
	}
	choices := root.Get("choices")
	if !choices.Exists() {
		return errors.New("missing choices")
	}
	if !choices.IsArray() {
		return errors.New("choices is not an array")
	}
	for i, choice := range choices.Array() {
		if !choice.IsObject() {
			return fmt.Errorf("choices[%d] is not an object", i)
		}
	}
	return nil
}

// newOpenAIRawStreamInvalidChunkFailoverError 处理"上游 SSE chunk 形态非法且尚未
// 向客户端写出任何字节"的情况：响应头还没提交，可以透明换号重试。
// FORK-ANCHOR: cc-raw-stream-response-shape-validation（二开：畸形 chunk 未写出时构造可换号错误）
func newOpenAIRawStreamInvalidChunkFailoverError(
	c *gin.Context,
	account *Account,
	upstreamRequestID string,
	cause error,
) *UpstreamFailoverError {
	recordOpenAIRawStreamInvalidChunk(c, account, upstreamRequestID, cause, "failover")
	headers := http.Header{}
	if id := strings.TrimSpace(upstreamRequestID); id != "" {
		headers.Set("x-request-id", id)
	}
	return &UpstreamFailoverError{
		StatusCode:      http.StatusBadGateway,
		ResponseBody:    openAIRawStreamTruncatedErrorBody(cause),
		ResponseHeaders: headers,
	}
}

// recordOpenAIRawStreamInvalidChunk 把上游流内畸形 chunk 记入 ops 上下文，使其在
// 错误日志与上游错误事件中可见。
// FORK-ANCHOR: cc-raw-stream-response-shape-validation（二开：畸形 chunk 记入 ops 上游错误事件）
func recordOpenAIRawStreamInvalidChunk(c *gin.Context, account *Account, upstreamRequestID string, cause error, kind string) {
	if c == nil {
		return
	}
	message := "Upstream Chat Completions stream chunk malformed: " + cause.Error()
	platform := PlatformOpenAI
	accountID := int64(0)
	accountName := ""
	if account != nil {
		platform = account.Platform
		accountID = account.ID
		accountName = account.Name
	}
	setOpsUpstreamError(c, http.StatusBadGateway, message, "")
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		ProxyID:            opsUpstreamProxyID(account),
		ProxyName:          opsUpstreamProxyName(account),
		Platform:           platform,
		AccountID:          accountID,
		AccountName:        accountName,
		UpstreamStatusCode: http.StatusBadGateway,
		UpstreamRequestID:  strings.TrimSpace(upstreamRequestID),
		Kind:               kind,
		Message:            message,
	})
}

// validateRawChatCompletionsResponseShape 校验上游非流式 Chat Completions 响应的基本形态：
// choices 必须为非空数组，且首元素带 message 对象。不满足时该响应不能当作一次
// 成功的 chat completion 透传给客户端，按上游响应非法处理。
// FORK-ANCHOR: cc-raw-nonstream-response-shape-validation（二开：C→C 非流式响应缺 choices/空数组/非数组/首元素缺 message 按上游响应非法处理）
func validateRawChatCompletionsResponseShape(body []byte) error {
	payload := unwrapCCDataEnvelope(body)
	choices := gjson.GetBytes(payload, "choices")
	if !choices.Exists() {
		return errors.New("missing choices")
	}
	if !choices.IsArray() {
		return errors.New("choices is not an array")
	}
	items := choices.Array()
	if len(items) == 0 {
		return errors.New("choices is empty")
	}
	message := items[0].Get("message")
	if !message.Exists() || !message.IsObject() {
		return errors.New("choices[0].message is missing")
	}
	return nil
}

// bufferRawChatCompletions 透传上游 CC 非流式 JSON 响应。
func (s *OpenAIGatewayService) bufferRawChatCompletions(
	c *gin.Context,
	resp *http.Response,
	account *Account,
	originalModel string,
	billingModel string,
	upstreamModel string,
	reasoningEffort *string,
	serviceTier *string,
	startTime time.Time,
) (*OpenAIForwardResult, error) {
	requestID := resp.Header.Get("x-request-id")

	respBody, err := ReadUpstreamResponseBody(resp.Body, s.cfg, c, openAITooLargeError)
	if err != nil {
		if !errors.Is(err, ErrUpstreamResponseBodyTooLarge) {
			writeChatCompletionsError(c, http.StatusBadGateway, "api_error", "Failed to read upstream response")
		}
		return nil, fmt.Errorf("read upstream body: %w", err)
	}
	// FORK-ANCHOR: cc-raw-nonstream-response-shape-validation（二开：C→C 非流式响应形态非法时以 Chat Completions 错误格式回写并返回）
	if shapeErr := validateRawChatCompletionsResponseShape(respBody); shapeErr != nil {
		writeChatCompletionsError(c, http.StatusBadGateway, "api_error", "Failed to parse upstream response")
		return nil, fmt.Errorf("invalid chat completions response: %w", shapeErr)
	}
	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}
	// FORK-ANCHOR: cc19-envelope-passthrough-observe
	// Cline 等上游把非流式响应包在 {"success":true,"data":{...}} 里。观察、安全标记、
	// reasoning 归一化与模型回写全部作用于解包后的 payload，否则这些钩子看不到
	// data 里的内容（模型观察不到、安全事件留不下证据、reasoning_content 补不出来）。
	enveloped := ccDataEnvelopePresent(respBody)
	payload := unwrapCCDataEnvelope(respBody)
	unwrapped := payload
	observer.ObserveOpenAI(payload, strings.TrimSpace(gjson.GetBytes(payload, "type").String()))
	MarkOpenAIUpstreamSafetyEvent(c, resp.StatusCode, payload, requestID)

	var usage OpenAIUsage
	// FORK-ANCHOR: cc-raw-usage-recognizable-fields（二开：C→C 非流式使用严格 usage 提取，空对象/字段未识别按缺失告警）
	// 提取作用于解包后的 payload，与上面的观察/安全标记同源（extractRawChatCompletionsUsage
	// 本身也兼容 data.usage，两处口径一致）。
	if parsedUsage, ok := extractRawChatCompletionsUsage(payload); ok {
		usage = parsedUsage
	} else {
		// FORK-ANCHOR: cc-raw-nonstream-missing-usage-warn（二开：usage 缺失或解析失败记 warn 日志，仍按 0 计费）
		var logCtx context.Context
		if c != nil && c.Request != nil {
			logCtx = c.Request.Context()
		}
		upstreamEndpoint := GetActualOpenAIUpstreamEndpoint(c)
		if upstreamEndpoint == "" {
			upstreamEndpoint = "/v1/chat/completions"
		}
		accountID := int64(0)
		if account != nil {
			accountID = account.ID
		}
		logger.FromContext(logCtx).Warn("openai chat_completions raw: upstream response missing usage",
			zap.String("request_id", firstNonEmpty(requestID, resp.Header.Get("xai-request-id"))),
			zap.String("original_model", originalModel),
			zap.String("upstream_model", upstreamModel),
			zap.String("upstream_endpoint", upstreamEndpoint),
			zap.Int64("account_id", accountID),
		)
	}
	// FORK-ANCHOR: cc19-envelope-grok-billing-model（二开：信封形态下 Grok 计费校验的响应模型回退取解包后 payload 的 model）
	// responseModel 顶层取 model；Cline 式信封回退到解包后 payload（即 data.model）里的 model，
	// 与观察/usage 提取同源，否则 Grok 计费校验拿不到上游回显模型。
	responseModel := firstNonEmpty(
		gjson.GetBytes(respBody, "model").String(),
		gjson.GetBytes(payload, "model").String(),
	)
	if requiresBillableGrokChatUsage(account, billingModel, upstreamModel, responseModel) && !hasBillableGrokChatUsage(usage) {
		upstreamRequestID := firstNonEmpty(requestID, resp.Header.Get("xai-request-id"))
		return nil, newGrokMissingUsageFailoverError(c, account, upstreamRequestID)
	}
	payload = applyRawChatCompletionsReasoningCompatResponse(account, upstreamModel, payload)
	payload = s.replaceModelInResponseBody(payload, upstreamModel, originalModel)
	// 改写结果写回响应体：信封形态包回 data 字段（客户端仍拿到 Cline 式信封），
	// 非信封形态直接用改写后的 payload。
	if enveloped {
		if !bytes.Equal(payload, unwrapped) {
			if rewrapped, rerr := sjson.SetRawBytes(respBody, "data", payload); rerr == nil {
				respBody = rewrapped
			}
		}
	} else {
		respBody = payload
	}

	if s.responseHeaderFilter != nil {
		responseheaders.WriteFilteredHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		c.Writer.Header().Set("Content-Type", ct)
	} else {
		c.Writer.Header().Set("Content-Type", "application/json")
	}
	c.Writer.WriteHeader(http.StatusOK)
	_, _ = c.Writer.Write(respBody)

	return &OpenAIForwardResult{
		RequestID:                     requestID,
		UpstreamHeaders:               resp.Header,
		Usage:                         usage,
		Model:                         originalModel,
		BillingModel:                  billingModel,
		UpstreamModel:                 upstreamModel,
		UpstreamResponseModel:         observedUpstreamResponseModel(c),
		UpstreamResponseModelConflict: observedUpstreamResponseModelConflict(c),
		UpstreamResponseServiceTier:   observedUpstreamResponseServiceTier(c),
		ReasoningEffort:               reasoningEffort,
		ServiceTier:                   resolvedOpenAIUpstreamServiceTier(c, serviceTier),
		Stream:                        false,
		Duration:                      time.Since(startTime),
		ImageCountUnmeasured:          true,
	}, nil
}

// buildOpenAIChatCompletionsURL 拼接上游 Chat Completions 端点 URL。
//
//   - base 已是 /chat/completions：原样返回
//   - base 以 /v1 结尾：追加 /chat/completions
//   - base 以其他版本段结尾（如 /v4）：追加 /chat/completions
//   - 其他情况：追加 /v1/chat/completions
//
// 与 buildOpenAIResponsesURL 是姐妹函数。
func buildOpenAIChatCompletionsURL(base string) string {
	return buildOpenAIEndpointURL(base, "/v1/chat/completions")
}

// newModelRequiresResponsesFailoverError 把「模型需要 Responses、当前账号只有
// FORK-ANCHOR: model-requires-responses-failover
// Chat Completions」编码成可切换账号的错误（issue #8020）。同一分组里只要有
// Responses 账号，handler 会换号重试；全部耗尽时客户端收到同样的 400 文案。
func newModelRequiresResponsesFailoverError(message string) *UpstreamFailoverError {
	body, err := json.Marshal(map[string]any{
		"error": map[string]any{
			"type":    "invalid_request_error",
			"message": message,
		},
	})
	if err != nil {
		body = []byte(`{"error":{"type":"invalid_request_error","message":"this model requires Responses for tool calls"}}`)
	}
	return &UpstreamFailoverError{
		StatusCode:      http.StatusBadRequest,
		ResponseBody:    body,
		ResponseHeaders: http.Header{"Content-Type": []string{"application/json"}},
	}
}
