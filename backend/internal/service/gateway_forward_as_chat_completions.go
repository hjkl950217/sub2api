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
	"slices"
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

// ForwardAsChatCompletions accepts an OpenAI Chat Completions API request body,
// converts it to Anthropic Messages format (chained via Responses format),
// forwards to the Anthropic upstream, and converts the response back to Chat
// Completions format. This enables Chat Completions clients to access Anthropic
// models through Anthropic platform groups.
func (s *GatewayService) ForwardAsChatCompletions(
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

	// 1. Parse Chat Completions request
	var ccReq apicompat.ChatCompletionsRequest
	if err := json.Unmarshal(body, &ccReq); err != nil {
		return nil, fmt.Errorf("parse chat completions request: %w", err)
	}
	originalModel := ccReq.Model
	clientStream := ccReq.Stream

	// 2. Resolve the final upstream model before model-specific conversion.
	// FORK-ANCHOR: cm-low-model-resolve-before-convert-platform（二开：模型映射提前到
	// chatCompletionsToResponses 之前并写回 ccReq.Model，采样参数门控与 effort 校验
	// 按映射后的上游模型名判定，与 C→R 路径 openai_gateway_chat_completions.go 口径统一；
	// 上游 4c51d5641 同样把映射提前并新增 dropChatHistoryReasoning，方向一致）
	mappedModel := originalModel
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

	// Claude refuses (reasoning_extraction) when earlier turns show reasoning as
	// visible text, so it is dropped here; other upstreams still get it back.
	if rejectsVisibleHistoryReasoning(mappedModel) {
		dropChatHistoryReasoning(ccReq.Messages)
	}
	// FORK-ANCHOR: cm-low-model-resolve-before-convert-platform（二开：转换前把映射后模型写回 ccReq.Model，
	// 采样参数门控与 effort 校验按映射后的上游模型名判定）
	ccReq.Model = mappedModel
	// 3. Convert CC → Responses → Anthropic (chained conversion)
	responsesReq, err := apicompat.ChatCompletionsToResponsesWithOptions(&ccReq, apicompat.ChatCompletionsToResponsesOptions{
		MinOutputTokens:         configuredMinOutputTokens(s.cfg),
		ReplayAnthropicThinking: chatReplaysAnthropicThinking(mappedModel),
	})
	if err != nil {
		writeChatInputAudioValidationError(c, err)
		return nil, fmt.Errorf("convert chat completions to responses: %w", err)
	}
	if err := validateClaude55Request(body, mappedModel); err != nil {
		writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, err
	}
	responsesReq.Model = mappedModel
	// FORK-ANCHOR: rm-low-previous-response-id-dropped-warn（二开：转换前记录被丢弃的续接 ID）
	warnDroppedPreviousResponseID(account, mappedModel, responsesReq.PreviousResponseID)
	anthropicReq, err := responsesToAnthropicForAccount(responsesReq, account)
	if err != nil {
		// FORK-ANCHOR: responses-anthropic-max-tokens-effort-conflict（二开：显式 max_output_tokens
		// 低于 thinking 预算是参数冲突，回 400 说明，不走 failover 换号）
		var conflict *apicompat.AnthropicRequestConflict
		if errors.As(err, &conflict) {
			writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", conflict.Error())
			return nil, err
		}
		if isClaude55SignedThinkingModel(mappedModel) {
			writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		}
		return nil, fmt.Errorf("convert responses to anthropic: %w", err)
	}

	// 3. Force upstream streaming
	anthropicReq.Stream = true
	reqStream := true

	// 4. Enable top-level automatic prompt caching for Claude API-key upstreams
	applyChatCompletionsAnthropicAutoCache(account, mappedModel, body, anthropicReq)

	logger.L().Debug("gateway forward_as_chat_completions: model mapping applied",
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
	if !account.IsOAuth() {
		// OAuth accounts get their id from the mimicry below.
		anthropicBody = withChatCompletionsMetadataUserID(body, anthropicBody)
		if account.Platform == PlatformAnthropic && account.Type == AccountTypeAPIKey && isClaudeAnthropicModel(mappedModel) {
			anthropicBody = withClaudeChatSessionFallback(c, anthropicBody)
		}
	}

	// 6. Apply Claude Code mimicry for OAuth accounts.
	// Chat Completions 协议进来的请求永远不是 Claude Code 客户端，所以对 OAuth 账号
	// 必须完整执行 /v1/messages 主路径上的伪装链路（system 重写 + normalize + metadata 注入），
	// 否则会被 Anthropic 判为第三方应用并扣 extra usage。
	// 见 applyClaudeCodeOAuthMimicryToBody 的 godoc。
	isClaudeCode := false
	shouldMimicClaudeCode := account.IsOAuth() && !isClaudeCode

	if shouldMimicClaudeCode {
		anthropicBody = s.applyClaudeCodeOAuthMimicryToBody(ctx, c, account, anthropicBody, anthropicReq.System, mappedModel)
	}

	// 7. 注入随对话前进的缓存断点并强制执行 cache_control 块数量限制。
	// Chat Completions 客户端同样不带 cache_control，不注入断点的话每轮
	// 只有 cache_read，新增长的内容永远不写缓存。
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
	for retriedRotatedToken, retriedSignature := false, false; ; {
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
		if resp.StatusCode == http.StatusBadRequest && !retriedSignature {
			// A replayed signature the upstream rejects: retry once without thinking blocks.
			// This does not read the rectifier switches (Enabled, ThinkingSignatureEnabled,
			// APIKeySignatureEnabled): main never sent these blocks on this path, so an API key
			// account on default settings would otherwise get a 400 that main did not produce.
			if deletions := thinkingBlockDeletions(anthropicBody); len(deletions) > 0 {
				respBody, _ := s.readUpstreamErrorBody(resp)
				_ = resp.Body.Close()
				resp.Body = io.NopCloser(bytes.NewReader(respBody))
				// settingService only supplies the custom API key keywords and may be nil.
				if s.isThinkingBlockSignatureError(respBody) || (s.settingService != nil && s.isSignatureErrorPattern(ctx, account, respBody)) {
					if retryBody, ok := applyJSONSpanEdits(anthropicBody, deletions); ok {
						anthropicBody = retryBody
						retriedSignature = true
						continue
					}
				}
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
				UpstreamURL:        safeUpstreamURL(upstreamReq.URL.String()),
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
			writeGatewayCCError(c, status, errType, errMsg)
			return nil, fmt.Errorf("upstream error: %d (passthrough rule matched)", resp.StatusCode)
		}

		statusCode, message := mapCompatClientError(resp.StatusCode, upstreamMsg)
		if account != nil && account.IsBedrock() && isBedrockContentFilterError(resp.StatusCode, respBody) && upstreamMsg != "" {
			statusCode, message = http.StatusBadRequest, upstreamMsg
		}
		// FORK-ANCHOR: cc-platform-error-type-by-status（二开：平台路径 4xx 错误 type 按状态码映射，
		// 与 native 路径 chatCompletionsErrorTypeForStatus 对齐；折叠后的 statusCode 保证 type 与状态码一致）
		errType := chatCompletionsErrorTypeForStatus(statusCode)
		if statusCode == http.StatusBadRequest && GetOpsCyberPolicy(c) != nil {
			errType = "invalid_request_error"
		}
		writeGatewayCCError(c, statusCode, errType, message)
		return nil, fmt.Errorf("upstream error: %d %s", resp.StatusCode, upstreamMsg)
	}

	if resp.StatusCode >= 200 && resp.StatusCode < 300 && s.rateLimitService != nil && account.IsAnthropicOAuthOrSetupToken() {
		s.rateLimitService.UpdateSessionWindow(ctx, account, resp.Header)
	}

	// 13. Handle normal response
	// Read Anthropic SSE → convert to Responses events → convert to CC format
	var result *ForwardResult
	var handleErr error
	if clientStream {
		writerSizeBeforeStream := c.Writer.Size()
		result, handleErr = s.handleCCStreamingFromAnthropic(resp, c, originalModel, mappedModel, reasoningEffort, startTime,
			// FORK-ANCHOR: cc-platform-include-usage-from-client（二开：平台路径 usage-only 块与 native 对齐，
			// 只在客户端显式请求 stream_options.include_usage 时下发）
			ccNativeStreamOptions{IncludeUsage: ccReq.StreamOptions != nil && ccReq.StreamOptions.IncludeUsage})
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
					writeGatewayCCError(c, http.StatusBadRequest, "invalid_request_error", msg)
				}
				return result, fmt.Errorf("claude safeguard: %s", msg)
			}
			// FORK-ANCHOR: sse-error-safe-after-comment-write (二开：CC 路径的流内 error 帧尚未携带
			// 注释后可安全切换的标记，维持 false，行为与合并前一致)
			return nil, s.sseStreamErrorEventFailover(ctx, c, account, resp, sseErr.RawData, mappedModel, c.Writer.Size() != writerSizeBeforeStream, false)
		case errors.Is(handleErr, errAnthropicNativeStreamIdle) && s.rateLimitService != nil:
			s.rateLimitService.HandleStreamTimeout(ctx, account, originalModel)
		}
	} else {
		result, handleErr = s.handleCCBufferedFromAnthropic(resp, c, originalModel, mappedModel, reasoningEffort, startTime)
		if errors.Is(handleErr, errCCBufferedIncompleteResponse) {
			return nil, s.ccBufferedIncompleteResponseFailover(c, account, resp)
		}
	}

	if result != nil {
		UpdateOpsCyberPolicyUsage(c, result.Usage.InputTokens+result.Usage.CacheCreationInputTokens+result.Usage.CacheReadInputTokens, result.Usage.OutputTokens)
	}
	return result, handleErr
}

var errCCBufferedIncompleteResponse = errors.New("upstream stream ended without a complete response")

func (s *GatewayService) ccBufferedIncompleteResponseFailover(c *gin.Context, account *Account, resp *http.Response) *UpstreamFailoverError {
	const message = "Upstream stream ended without a complete response"
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		ProxyID: opsUpstreamProxyID(account), ProxyName: opsUpstreamProxyName(account),
		Platform: account.Platform, AccountID: account.ID, AccountName: account.Name,
		UpstreamStatusCode: http.StatusBadGateway, UpstreamRequestID: resp.Header.Get("x-request-id"),
		Kind: "failover", Message: message,
	})
	body, _ := json.Marshal(gin.H{"error": gin.H{"type": "server_error", "message": message}})
	return &UpstreamFailoverError{
		StatusCode: http.StatusBadGateway, ResponseBody: body, ResponseHeaders: resp.Header.Clone(),
		RetryableOnSameAccount: account.IsPoolMode() && account.IsPoolModeRetryableStatus(http.StatusBadGateway),
		// An upstream stream ending early may repeat for the same request.
		SameAccountRetryMax: 1, Scope: GatewayFailureScopeProvider,
	}
}

// extractCCReasoningEffortFromBody reads reasoning effort from a Chat Completions
// request body. It checks both nested (reasoning.effort) and flat (reasoning_effort)
// formats used by OpenAI-compatible clients.
func extractCCReasoningEffortFromBody(body []byte, modelCandidates ...string) *string {
	raw := strings.TrimSpace(gjson.GetBytes(body, "reasoning.effort").String())
	if raw == "" {
		raw = strings.TrimSpace(gjson.GetBytes(body, "reasoning_effort").String())
	}
	if raw == "" {
		return nil
	}
	model := firstNonEmpty(modelCandidates...)
	if model == "" {
		model = strings.TrimSpace(gjson.GetBytes(body, "model").String())
	}
	normalized := normalizeOpenAIUsageReasoningEffort(raw, model)
	if normalized == "" {
		return nil
	}
	return &normalized
}

// FORK-ANCHOR: cc-anthropic-buffered-signature-delta (二开：CC 缓冲非流式 delta 组装补齐 signature_delta)
// applyAnthropicBufferedContentDelta 把单个 content_block_delta 累加到正在组装的
// Anthropic 响应。signature_delta 必须累加进 thinking 块的 Signature：Claude 5.5 系
// 模型靠它让 AnthropicToResponsesResponse 组出 encrypted_content 信封，与流式分支及
// responses 非流式路径保持一致。
//
// FORK-ANCHOR: responses-anthropic-buffered-tool-seed（二开：CC 缓冲路径也走种子规则，有 delta 时丢弃
// content_block_start 内联 input，避免拼接出非法 arguments；缺 index 的 delta 回退到唯一在开块）
func applyAnthropicBufferedContentDelta(finalResp *apicompat.AnthropicResponse, toolInputs map[int]*anthropicBufferedToolInputs, event *apicompat.AnthropicStreamEvent) {
	if finalResp == nil || event == nil || event.Delta == nil {
		return
	}
	fallbackIdx := -1
	if event.Index == nil && len(finalResp.Content) == 1 {
		fallbackIdx = 0
	}
	applyAnthropicBufferedInputDelta(finalResp, toolInputs, event, fallbackIdx)
}

// chatReplaysAnthropicThinking reports whether Chat carries signed thinking blocks for the
// upstream model: one that signs them, under a name /v1/messages also treats as Claude.
// A prefixed spelling such as anthropic/claude-opus-5-5 passes the first test only.
//
// FORK-ANCHOR: cc-replay-gate-bare-model-only（二开：thinking-protocol-prefix-normalization 让
// ShouldPreFilterThinkingBlocks 对带 provider/区域前缀的模型名也判 anthropic-strict，但
// /v1/messages 只把裸名当 Claude，回放门控因此额外要求裸名）
func chatReplaysAnthropicThinking(mappedModel string) bool {
	if !isClaude55SignedThinkingModel(mappedModel) {
		return false
	}
	bare := strings.ToLower(strings.TrimSpace(mappedModel))
	if bare != normalizeThinkingProtocolModelID(bare) {
		return false
	}
	return ShouldPreFilterThinkingBlocks(mappedModel)
}

// thinkingBlockDeletions returns the edits that delete the thinking and redacted_thinking
// blocks of an Anthropic request, and any message left empty, each with one adjacent comma.
// It only reads body. Applying the edits leaves every other byte as first sent.
func thinkingBlockDeletions(body []byte) []jsonSpanEdit {
	view := openAIWSPayloadStringView(body)
	var edits []jsonSpanEdit
	deleteItems := func(items []gjson.Result, drop func(gjson.Result) bool) {
		kept := false
		for i, item := range items {
			if !drop(item) {
				kept = true
				continue
			}
			start, end := item.Index, item.Index+len(item.Raw)
			if kept {
				start = items[i-1].Index + len(items[i-1].Raw)
			} else if i+1 < len(items) {
				end = items[i+1].Index
			}
			edits = append(edits, jsonSpanEdit{start: start, end: end, originalRaw: view[start:end]})
		}
	}
	isThinking := func(block gjson.Result) bool {
		t := block.Get("type").String()
		return t == "thinking" || t == "redacted_thinking"
	}
	deleteItems(gjson.Get(view, "messages").Array(), func(msg gjson.Result) bool {
		content := msg.Get("content")
		if !content.IsArray() {
			return false
		}
		blocks := content.Array()
		if len(blocks) > 0 && !slices.ContainsFunc(blocks, func(b gjson.Result) bool { return !isThinking(b) }) {
			return true
		}
		deleteItems(blocks, isThinking)
		return false
	})
	return edits
}

// handleCCBufferedFromAnthropic reads Anthropic SSE events, assembles the full
// response, then converts Anthropic → Responses → Chat Completions.
func (s *GatewayService) handleCCBufferedFromAnthropic(
	resp *http.Response,
	c *gin.Context,
	originalModel string,
	mappedModel string,
	reasoningEffort *string,
	startTime time.Time,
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

	var finalResp *apicompat.AnthropicResponse
	var usage ClaudeUsage
	sawMessageStop := false
	streamStatus := &anthropicCompatStream{body: resp.Body}
	// FORK-ANCHOR: responses-anthropic-buffered-tool-seed（二开：CC 缓冲组装的工具参数种子与 delta 状态）
	toolInputs := make(map[int]*anthropicBufferedToolInputs)

	// FORK-ANCHOR: cc-platform-sse-frame-reader（二开：缓冲路径也按完整 SSE 事件帧读取，
	// 支持 data-only、多行 data、event 在 data 之后、payload 缺 type 时用 event 名回填与 [DONE]）
	streamInterval := anthropicNativeStreamInterval(s.cfg)
	pump := newAnthropicNativeLinePump(scanner, streamInterval, s.cfg)
	defer pump.stop()
	frameReader := newAnthropicSSEFrameReader(pump)
	for {
		eventName, payload, rerr := frameReader.next()
		if rerr != nil {
			if !errors.Is(rerr, io.EOF) && !errors.Is(rerr, context.Canceled) && !errors.Is(rerr, context.DeadlineExceeded) {
				logger.L().Warn("forward_as_cc buffered: read error",
					zap.Error(rerr),
					zap.String("request_id", requestID),
				)
			}
			streamStatus.readErr = rerr
			break
		}
		if payload == "" {
			continue
		}
		if isAnthropicNativeDoneSentinel(payload) {
			streamStatus.markTerminal()
			sawMessageStop = true
			break
		}

		var event apicompat.AnthropicStreamEvent
		if err := json.Unmarshal([]byte(payload), &event); err != nil {
			continue
		}
		if event.Type == "" {
			event.Type = eventName
		}

		observer.ObserveAnthropic([]byte(payload))
		MarkClaudeRefusalPayload(c, "", []byte(payload), &usage)
		streamStatus.observe(&event, payload)
		if streamStatus.upstreamErrType != "" {
			break
		}

		// message_start carries the initial response structure and cache usage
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
		if event.Type == "content_block_start" && event.ContentBlock != nil && finalResp != nil {
			finalResp.Content = append(finalResp.Content, *event.ContentBlock)
			// FORK-ANCHOR: responses-anthropic-buffered-tool-seed（二开：记录 content_block_start 内联工具参数种子）
			if event.ContentBlock.Type == "tool_use" {
				idx := len(finalResp.Content) - 1
				toolInputs[idx] = &anthropicBufferedToolInputs{seed: event.ContentBlock.Input}
			}
		}
		if event.Type == "content_block_delta" && event.Delta != nil && finalResp != nil {
			// FORK-ANCHOR: cc-anthropic-buffered-signature-delta (二开：CC 缓冲路径补齐 signature_delta，与 responses 路径一致)
			applyAnthropicBufferedContentDelta(finalResp, toolInputs, &event)
		}
	}

	if failure := streamStatus.failure(); failure != nil {
		_ = resp.Body.Close()
		if failure.errType == "stream_incomplete" && !usage.hasObservedTokens() && !c.Writer.Written() && !IsResponseCommitted(c) {
			return nil, errCCBufferedIncompleteResponse
		}
		// FORK-ANCHOR: compat-buffered-failover-on-no-usage
		// 未观测到 usage 时不写响应，交给 handler 换号重试（issue #7797）。
		// 已经写给客户端的响应无法撤销，这种情况不能换号（#8690 的同一个前提）。
		if !claudeUsageObserved(usage) && !c.Writer.Written() && !IsResponseCommitted(c) {
			return nil, newAnthropicCompatBufferedFailoverError(failure.message)
		}
		statusCode, errType := http.StatusBadGateway, "server_error"
		if streamStatus.upstreamErrPayload != "" && MarkClaudeSafeguardError(c, "", http.StatusOK, []byte(streamStatus.upstreamErrPayload), &usage) {
			statusCode, errType = http.StatusBadRequest, "invalid_request_error"
		}
		writeGatewayCCError(c, statusCode, errType, failure.message)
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
		if !usage.hasObservedTokens() && !c.Writer.Written() && !IsResponseCommitted(c) {
			return nil, errCCBufferedIncompleteResponse
		}
		if !claudeUsageObserved(usage) && !c.Writer.Written() && !IsResponseCommitted(c) {
			return nil, newAnthropicCompatBufferedFailoverError("Upstream stream ended without a response")
		}
		writeGatewayCCError(c, http.StatusBadGateway, "server_error", "Upstream stream ended without a response")
		return bufferedCompatPartialResult(resp, requestID, usage, originalModel, mappedModel, reasoningEffort, startTime),
			fmt.Errorf("stream usage incomplete: upstream stream ended without response")
	}

	// 没有 message_stop 说明上游被截断。已计量 usage 时按 502 返回并让 handler
	// FORK-ANCHOR: compat-buffered-truncation
	// 照常计费；未计量则交给换号重试，避免把半截内容当成功（issue #7797）。
	if !sawMessageStop {
		if !claudeUsageObserved(usage) {
			return nil, newAnthropicCompatBufferedFailoverError("Upstream stream ended before completion")
		}
		writeGatewayCCError(c, http.StatusBadGateway, "server_error", "Upstream stream ended before completion")
		return bufferedCompatPartialResult(resp, requestID, usage, originalModel, mappedModel, reasoningEffort, startTime),
			fmt.Errorf("stream usage incomplete: missing terminal event")
	}

	// Update usage from accumulated delta
	normalizeAnthropicEventUsageForResponses(&apicompat.AnthropicStreamEvent{Message: finalResp}, usage)

	// FORK-ANCHOR: responses-anthropic-buffered-tool-seed（二开：写回前把工具参数结算成合法 JSON）
	finalizeAnthropicBufferedToolInputs(finalResp, toolInputs)

	// Chain: Anthropic → Responses → Chat Completions
	if chatReplaysAnthropicThinking(mappedModel) {
		finalResp.Model = mappedModel
	}
	responsesResp := apicompat.AnthropicToResponsesResponse(finalResp)
	ccResp := apicompat.ResponsesToChatCompletionsWithOptions(responsesResp, originalModel, apicompat.ResponsesToChatCompletionsOptions{
		AnthropicReasoningDetails: chatReplaysAnthropicThinking(mappedModel),
	})

	if s.responseHeaderFilter != nil {
		responseheaders.WriteFilteredHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
	}
	// 非流式响应必须是 application/json。上游被强制流式后会返回
	// Content-Type: text/event-stream，经 WriteFilteredHeaders 透传后会污染
	// 响应头；而 c.Data/c.JSON 走 Gin 的 writeContentType（仅当头不存在时才设置），
	// 无法覆盖已存在的 SSE 头。这里显式 Set 强制改回 JSON，避免下游中间层
	// （如 new-api）按 Content-Type 误判为流式。
	c.Writer.Header().Set("Content-Type", "application/json; charset=utf-8")
	// Marshal then bytes-replace so tool name mapping is reversed at byte level
	// (parity with Parrot non-stream flow that marshals → restore → emit).
	if respBytes, err := json.Marshal(ccResp); err == nil {
		respBytes = reverseToolNamesIfPresent(c, respBytes)
		c.Data(http.StatusOK, "application/json; charset=utf-8", respBytes)
	} else {
		c.JSON(http.StatusOK, ccResp)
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

// handleCCStreamingFromAnthropic reads Anthropic SSE events, converts each
// to Responses events, then to Chat Completions chunks, and writes them.
func (s *GatewayService) handleCCStreamingFromAnthropic(
	resp *http.Response,
	c *gin.Context,
	originalModel string,
	mappedModel string,
	reasoningEffort *string,
	startTime time.Time,
	opts ...ccNativeStreamOptions,
) (*ForwardResult, error) {
	var includeUsage bool
	if len(opts) > 0 {
		includeUsage = opts[0].IncludeUsage
	}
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

	// Use Anthropic→Responses state machine, then convert Responses→CC
	anthState := apicompat.NewAnthropicEventToResponsesState()
	anthState.Model = originalModel
	anthState.PreserveThinkingSignatures = chatReplaysAnthropicThinking(mappedModel)
	ccState := apicompat.NewResponsesEventToChatState()
	ccState.Model = originalModel
	// FORK-ANCHOR: cc-platform-include-usage-from-client（二开：usage-only 块要求客户端显式请求且上游确实报过 usage，
	// 与 native 路径 cc-native-include-usage-from-client 同口径）
	ccState.IncludeUsage = false
	sawUsageObject := false
	refreshIncludeUsage := func() {
		ccState.IncludeUsage = includeUsage && sawUsageObject
	}
	ccState.AnthropicReasoningDetails = chatReplaysAnthropicThinking(mappedModel)
	toolNameRestorer := newToolNameStreamRestorer(toolNameRewriteFromContext(c))

	var usage ClaudeUsage
	var firstTokenMs *int
	firstChunk := true
	writerSizeBeforeStream := c.Writer.Size()
	// FORK-ANCHOR: cm-low-late-usage-replay-platform（二开：终态事件时刻的计费值快照；
	// 尾窗口内迟到合并的 usage 与快照不一致时，[DONE] 前补发 usage-only chunk，
	// 保证客户端可见 usage 与计费一致）
	var lateUsageTerminalSnapshot *ClaudeUsage

	stream := newAnthropicCompatStream(s.cfg, c, resp, "forward_as_cc", requestID)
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

	writeChunk := func(chunk apicompat.ChatCompletionsChunk) bool {
		sse, err := apicompat.ChatChunkToSSE(chunk)
		if err != nil {
			return false
		}
		// Reverse tool name mapping: fake → real, per-chunk bytes.Replace.
		// c 可能持有请求侧注入的 ToolNameRewrite；无则仅做静态前缀还原。
		out := reverseToolNamesIfPresentString(c, sse)
		if _, err := fmt.Fprint(c.Writer, out); err != nil {
			return true // client disconnected
		}
		return false
	}

	processAnthropicEvent := func(event *apicompat.AnthropicStreamEvent) {
		if event == nil {
			return
		}
		if event.Type == "ping" {
			if stream.clientDisconnected {
				return
			}
			if _, err := fmt.Fprint(c.Writer, ": ping\n\n"); err != nil {
				stream.markClientDisconnected()
				return
			}
			c.Writer.Flush()
			return
		}
		if firstChunk {
			firstChunk = false
			ms := int(time.Since(startTime).Milliseconds())
			firstTokenMs = &ms
		}

		// Extract usage from message_delta
		if event.Type == "message_delta" && event.Usage != nil {
			mergeAnthropicUsage(&usage, *event.Usage)
		}
		// Also capture usage from message_start (carries cache fields)
		if event.Type == "message_start" && event.Message != nil {
			mergeAnthropicUsage(&usage, event.Message.Usage)
		}
		if stream.clientDisconnected {
			return
		}

		// Keep the outward Responses/Chat usage on the same normalized buckets used
		// for billing, including converter handlers that consume event usage.
		syncAnthropicResponsesUsage(anthState, usage)
		normalizeAnthropicEventUsageForResponses(event, usage)

		// Chain: Anthropic event → Responses events → CC chunks
		completedBefore := anthState.CompletedSent
		responsesEvents := apicompat.AnthropicEventToResponsesEvents(event, anthState)
		// FORK-ANCHOR: cm-low-late-usage-replay-platform（二开：终态事件首次发出时记下客户端
		// 可见的计费值；此后尾窗口内合并的迟到 usage 不再下发客户端，收尾时比对补发）
		if !completedBefore && anthState.CompletedSent && lateUsageTerminalSnapshot == nil {
			snapshot := usage
			lateUsageTerminalSnapshot = &snapshot
		}
		for _, resEvt := range responsesEvents {
			ccChunks := apicompat.ResponsesEventToChatChunks(&resEvt, ccState)
			for _, chunk := range ccChunks {
				if disconnected := writeChunk(chunk); disconnected {
					stream.markClientDisconnected()
					return
				}
			}
		}
		c.Writer.Flush()
	}

	// FORK-ANCHOR: cc-platform-sse-frame-reader（二开：流式路径按完整 SSE 事件帧读取，
	// 支持 data-only、多行 data、event/data 顺序颠倒与 [DONE] 终止哨兵）
	for {
		eventName, payload, ok := stream.nextFrame()
		if !ok {
			break
		}
		if strings.TrimSpace(payload) == "" {
			continue
		}
		if isAnthropicNativeDoneSentinel(payload) {
			stream.markTerminal()
			break
		}

		var restored [2][]byte
		n := 1
		if toolNameRestorer == nil {
			restored[0] = streamEventBytes(payload)
		} else {
			n = toolNameRestorer.restoreInto(streamEventBytes(payload), &restored)
		}
		for _, eventPayload := range restored[:n] {
			var event apicompat.AnthropicStreamEvent
			if err := json.Unmarshal(eventPayload, &event); err != nil {
				continue
			}
			if event.Type == "" {
				event.Type = eventName
			}

			// FORK-ANCHOR: cc-platform-include-usage-from-client（二开：记录上游是否真的报过 usage 对象，
			// usage-only 块需同时满足客户端显式请求）
			if anthropicChatStreamHasUsage(&event, string(eventPayload)) || event.Usage != nil {
				sawUsageObject = true
			}
			refreshIncludeUsage()

			observer.ObserveAnthropic(eventPayload)
			MarkClaudeRefusalPayload(c, "", eventPayload, &usage)
			stream.observe(&event, string(eventPayload))
			if stream.upstreamErrType != "" {
				break
			}
			processAnthropicEvent(&event)
		}
		if stream.upstreamErrType != "" {
			break
		}
	}

	flushToolNameCarry(c, c.Writer.Size() != writerSizeBeforeStream, toolNameRestorer, processAnthropicEvent)
	if stream.upstreamErrPayload != "" {
		MarkClaudeSafeguardError(c, "", http.StatusOK, []byte(stream.upstreamErrPayload), &usage)
	}
	if failure := stream.failure(); failure != nil {
		return finishAnthropicCompatStreamFailure(c, writerSizeBeforeStream, failure, resultWithUsage(), func() {
			writeAnthropicCompatCCStreamFailure(c, failure)
		})
	}
	if stream.clientDisconnected {
		return resultWithUsage(), nil
	}
	// FORK-ANCHOR: cc-empty-upstream-stream-failure（二开：上游 200 空流不再按成功写出
	// 空 finish + [DONE]；没有任何模型事件时按流失败返回错误并写协议内错误帧）
	if !stream.sawMessageStart && firstChunk {
		failure := &anthropicCompatStreamFailure{
			err:     errors.New("stream usage incomplete: empty upstream stream"),
			errType: "empty_response",
			message: "Upstream completed without any model output",
		}
		return finishAnthropicCompatStreamFailure(c, writerSizeBeforeStream, failure, resultWithUsage(), func() {
			writeAnthropicCompatCCStreamFailure(c, failure)
		})
	}

	// Finalize both state machines
	finalResEvents := apicompat.FinalizeAnthropicResponsesStream(anthState)
	for _, resEvt := range finalResEvents {
		ccChunks := apicompat.ResponsesEventToChatChunks(&resEvt, ccState)
		for _, chunk := range ccChunks {
			writeChunk(chunk) //nolint:errcheck
		}
	}
	finalCCChunks := apicompat.FinalizeResponsesChatStream(ccState)
	for _, chunk := range finalCCChunks {
		writeChunk(chunk) //nolint:errcheck
	}

	// FORK-ANCHOR: cm-low-late-usage-replay-platform（二开：终态后迟到 usage 只进了计费；
	// 客户端显式请求 include_usage 且计费值与终态已发值不一致时，[DONE] 前补发
	// usage-only chunk（choices:[]），形态与 finalize 的 usage 块一致）
	if lateUsageTerminalSnapshot != nil && ccState.IncludeUsage && ccState.Usage != nil &&
		claudeUsageBillingBucketsChanged(*lateUsageTerminalSnapshot, usage) {
		writeChunk(apicompat.ChatCompletionsChunk{
			ID:          ccState.ID,
			Object:      "chat.completion.chunk",
			Created:     ccState.Created,
			Model:       ccState.Model,
			ServiceTier: ccState.ServiceTier,
			Choices:     []apicompat.ChatChunkChoice{},
			Usage:       claudeUsageToLateChatUsage(&usage),
		})
		c.Writer.Flush()
	}

	// Write [DONE] marker
	fmt.Fprint(c.Writer, "data: [DONE]\n\n") //nolint:errcheck
	c.Writer.Flush()

	return resultWithUsage(), nil
}

// writeGatewayCCError writes an error in OpenAI Chat Completions format for
// the Anthropic-upstream CC forwarding path. When a slot-wait keepalive has
// already committed HTTP 200 text/event-stream headers, emit an SSE error
// data frame instead of raw JSON.
func writeGatewayCCError(c *gin.Context, statusCode int, errType, message string) {
	MarkResponseCommitted(c)
	if gatewaySSEStarted(c) {
		MarkOpsStreamError(c, errType, message, statusCode)
		payload, err := json.Marshal(gin.H{
			"error": gin.H{
				"type":    errType,
				"message": message,
			},
		})
		if err == nil {
			_, _ = io.WriteString(c.Writer, "data: "+string(payload)+"\n\n")
			c.Writer.Flush()
		}
		return
	}
	c.JSON(statusCode, gin.H{
		"error": gin.H{
			"type":    errType,
			"message": message,
		},
	})
}

// anthropicChatStreamHasUsage distinguishes an explicit zero-valued usage object
// from omitted/null usage before the Anthropic→Responses conversion loses that distinction.
func anthropicChatStreamHasUsage(event *apicompat.AnthropicStreamEvent, payload string) bool {
	switch event.Type {
	case "message_start":
		return event.Message != nil && gjson.Get(payload, "message.usage").IsObject()
	case "message_delta":
		return event.Usage != nil
	default:
		return false
	}
}

// FORK-ANCHOR: cm-low-late-usage-replay-platform（二开：计费桶变化判定与迟到 usage 补发块构造，
// 平台路径与 native 路径共用）
// claudeUsageBillingBucketsChanged 比较终态快照与当前计费值是否落在不同的桶上；
// thinkingTokens 一并比较，迟到 usage 只改思考细分时也要补发。
func claudeUsageBillingBucketsChanged(terminal, current ClaudeUsage) bool {
	return terminal.InputTokens != current.InputTokens ||
		terminal.OutputTokens != current.OutputTokens ||
		terminal.CacheReadInputTokens != current.CacheReadInputTokens ||
		terminal.CacheCreationInputTokens != current.CacheCreationInputTokens ||
		terminal.thinkingTokens != current.thinkingTokens
}

// claudeUsageToLateChatUsage 把计费用的 ClaudeUsage 转成 Chat Completions 的
// usage 结构，字段口径与终态事件的 usage 块一致（prompt_tokens 为含缓存的总输入，
// cached_tokens/cache_creation_tokens 走 prompt_tokens_details，思考 token 按
// output_tokens 封顶后走 completion_tokens_details.reasoning_tokens）。
func claudeUsageToLateChatUsage(u *ClaudeUsage) *apicompat.ChatUsage {
	if u == nil {
		return nil
	}
	totalInput := u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens
	chatUsage := &apicompat.ChatUsage{
		PromptTokens:     totalInput,
		CompletionTokens: u.OutputTokens,
		TotalTokens:      totalInput + u.OutputTokens,
	}
	if u.CacheReadInputTokens > 0 || u.CacheCreationInputTokens > 0 {
		details := &apicompat.ChatTokenDetails{}
		if u.CacheReadInputTokens > 0 {
			details.CachedTokens = u.CacheReadInputTokens
		}
		if u.CacheCreationInputTokens > 0 {
			details.CacheCreationTokens = u.CacheCreationInputTokens
		}
		chatUsage.PromptTokensDetails = details
	}
	if u.thinkingTokens > 0 {
		reasoning := min(max(u.thinkingTokens, 0), max(u.OutputTokens, 0))
		if reasoning > 0 {
			chatUsage.CompletionTokensDetails = &apicompat.ChatTokenDetails{ReasoningTokens: reasoning}
		}
	}
	return chatUsage
}
