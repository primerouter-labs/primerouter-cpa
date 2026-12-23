package kiro

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/facts"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kiro4cpa/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kiro4cpa/hostapi"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kiro4cpa/models"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type statusError struct {
	code int
	msg  string
}

func (e statusError) Error() string   { return e.msg }
func (e statusError) StatusCode() int { return e.code }

// Executor implements coreauth.ProviderExecutor for Kiro with zero internal retries or cooldowns.
type Executor struct{}

// NewExecutor returns a stateless Kiro ProviderExecutor.
func NewExecutor() *Executor {
	return &Executor{}
}

// Identifier returns the provider key "kiro".
func (e *Executor) Identifier() string {
	return models.ProviderName
}

// RequestToFormat declares Kiro's internal payload format as Claude Messages.
func (e *Executor) RequestToFormat(_ cliproxyexecutor.Request, _ cliproxyexecutor.Options) sdktranslator.Format {
	return sdktranslator.FormatClaude
}

// ParseAuthJSON validates raw Kiro auth_json bytes or metadata.
func ParseAuthJSON(raw []byte) (Credential, map[string]any, error) {
	return decodeCredential(raw)
}

func credentialFromAuth(auth *coreauth.Auth) (Credential, map[string]any, error) {
	if auth == nil {
		return Credential{}, nil, statusError{code: http.StatusUnauthorized, msg: "missing kiro auth"}
	}
	var raw []byte
	if auth.Attributes != nil {
		if s := strings.TrimSpace(auth.Attributes["raw_auth_json"]); s != "" {
			raw = []byte(s)
		}
	}
	if len(raw) == 0 && auth.Metadata != nil {
		b, err := json.Marshal(auth.Metadata)
		if err != nil {
			return Credential{}, nil, statusError{code: http.StatusUnauthorized, msg: err.Error()}
		}
		raw = b
	}
	cred, fields, err := decodeCredential(raw)
	if err != nil {
		return Credential{}, nil, statusError{code: http.StatusUnauthorized, msg: err.Error()}
	}
	if auth.Metadata != nil {
		if _, hasCatalog := fields[catalogKey]; !hasCatalog {
			if stored, ok := auth.Metadata[catalogKey]; ok {
				fields = cloneMap(fields)
				fields[catalogKey] = stored
			}
		}
	}
	return cred, fields, nil
}

func contextWithAuthClient(ctx context.Context, auth *coreauth.Auth) (context.Context, error) {
	proxyURL := ""
	if auth != nil {
		proxyURL = auth.ProxyURL
	}
	client, err := hostapi.BuildHTTPClient(proxyURL, 0)
	if err != nil {
		return ctx, err
	}
	return hostapi.WithHTTPClient(ctx, client), nil
}

// Execute sends a single non-streaming Kiro generation request (zero retries, zero cooldowns).
func (e *Executor) Execute(ctx context.Context, auth *coreauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	rec := facts.RecorderFromContext(ctx)
	cred, fields, err := credentialFromAuth(auth)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	ctx, err = contextWithAuthClient(ctx, auth)
	if err != nil {
		return cliproxyexecutor.Response{}, statusError{code: http.StatusBadGateway, msg: err.Error()}
	}

	to := sdktranslator.FromString("claude")
	from := opts.SourceFormat
	if from == "" {
		from = to
	}
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	if responseFormat == "" {
		responseFormat = from
	}
	originalReq := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalReq = opts.OriginalRequest
	}

	tStart := time.Now()
	claudePayload := req.Payload
	if from != to {
		claudePayload = sdktranslator.TranslateRequest(from, to, req.Model, req.Payload, false)
	}
	conv, errConv := convertClaudeRequest(claudePayload, cred, fields, reasoningEffortFromRequest(ctx, opts))
	rec.RecordTranslateDuration(time.Since(tStart))
	if errConv != nil {
		return cliproxyexecutor.Response{}, statusError{code: http.StatusBadRequest, msg: errConv.Error()}
	}
	conv.applyClientReasoning(string(from), originalReq, false)

	cfg := config.Get()
	httpReq, errGen := generateRequest(cred, conv, cfg)
	if errGen != nil {
		return cliproxyexecutor.Response{}, statusError{code: http.StatusBadRequest, msg: errGen.Error()}
	}
	rec.RecordInferencePayload(conv.ModelID, conv.ObservedThinking)

	resp, errDo := hostapi.HTTPDoWithContext(facts.WithInferenceRequest(ctx), httpReq)
	if errDo != nil {
		return cliproxyexecutor.Response{}, errDo
	}
	if resp.StatusCode != http.StatusOK {
		upErr := classifyUpstream(resp.StatusCode, resp.Body)
		rec.RecordUpstreamError(resp.StatusCode, facts.ExtractErrorCode(resp.Body), string(resp.Body))
		rec.RecordTerminalError("upstream_error", facts.ExtractErrorCode(resp.Body), string(resp.Body))
		return cliproxyexecutor.Response{}, statusError{code: httpStatusForUpstream(upErr, resp.StatusCode), msg: upErr.Error()}
	}
	rec.RecordResponseModel(conv.ModelID)

	var collector responseCollector
	defer func() {
		recordKiroUsage(rec, collector.rawUsageJSON())
	}()
	var dec Decoder
	for _, f := range dec.Feed(resp.Body) {
		ev, errEv := DecodeEvent(f)
		if errEv != nil {
			rec.RecordUpstreamError(0, "upstream_stream_error", errEv.Error())
			rec.RecordTerminalError("upstream_stream_error", "upstream_stream_error", errEv.Error())
			return cliproxyexecutor.Response{}, statusError{code: http.StatusBadGateway, msg: errEv.Error()}
		}
		collector.add(ev)
	}
	if errFin := dec.Finish(); errFin != nil {
		rec.RecordUpstreamError(0, "upstream_stream_error", errFin.Error())
		rec.RecordTerminalError("upstream_stream_error", "upstream_stream_error", errFin.Error())
		return cliproxyexecutor.Response{}, statusError{code: http.StatusBadGateway, msg: errFin.Error()}
	}
	if validationErr := collector.validate(); validationErr != nil {
		rec.RecordUpstreamError(0, validationErr.Code, validationErr.Error())
		rec.RecordTerminalError("upstream_stream_error", validationErr.Code, validationErr.Error())
		return cliproxyexecutor.Response{}, statusError{code: http.StatusBadGateway, msg: validationErr.Error()}
	}

	claudeMessage := collector.message(conv)
	tResp := time.Now()
	outPayload := claudeMessage
	if responseFormat != to {
		var param any
		outPayload = sdktranslator.TranslateNonStream(ctx, to, responseFormat, req.Model, originalReq, claudePayload, claudeMessage, &param)
	}
	rec.RecordTranslateDuration(time.Since(tResp))

	return cliproxyexecutor.Response{
		Payload: outPayload,
		Headers: resp.Headers,
	}, nil
}

// ExecuteStream opens a single Kiro event stream and translates events downstream with zero retry.
func (e *Executor) ExecuteStream(ctx context.Context, auth *coreauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	rec := facts.RecorderFromContext(ctx)
	cred, fields, err := credentialFromAuth(auth)
	if err != nil {
		return nil, err
	}
	ctx, err = contextWithAuthClient(ctx, auth)
	if err != nil {
		return nil, statusError{code: http.StatusBadGateway, msg: err.Error()}
	}

	to := sdktranslator.FromString("claude")
	from := opts.SourceFormat
	if from == "" {
		from = to
	}
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	if responseFormat == "" {
		responseFormat = from
	}
	originalReq := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalReq = opts.OriginalRequest
	}

	tStart := time.Now()
	claudePayload := req.Payload
	if from != to {
		claudePayload = sdktranslator.TranslateRequest(from, to, req.Model, req.Payload, true)
	}
	conv, errConv := convertClaudeRequest(claudePayload, cred, fields, reasoningEffortFromRequest(ctx, opts))
	rec.RecordTranslateDuration(time.Since(tStart))
	if errConv != nil {
		return nil, statusError{code: http.StatusBadRequest, msg: errConv.Error()}
	}
	conv.applyClientReasoning(string(from), originalReq, true)

	cfg := config.Get()
	httpReq, errGen := generateRequest(cred, conv, cfg)
	if errGen != nil {
		return nil, statusError{code: http.StatusBadRequest, msg: errGen.Error()}
	}
	rec.RecordInferencePayload(conv.ModelID, conv.ObservedThinking)

	httpResp, errDo := hostapi.HTTPDoStreamWithContext(facts.WithInferenceRequest(ctx), httpReq)
	if errDo != nil {
		return nil, errDo
	}
	if httpResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(httpResp.Body)
		_ = httpResp.Body.Close()
		upErr := classifyUpstream(httpResp.StatusCode, body)
		rec.RecordUpstreamError(httpResp.StatusCode, facts.ExtractErrorCode(body), string(body))
		rec.RecordTerminalError("upstream_error", facts.ExtractErrorCode(body), string(body))
		return nil, statusError{code: httpStatusForUpstream(upErr, httpResp.StatusCode), msg: upErr.Error()}
	}
	rec.RecordResponseModel(conv.ModelID)

	chunks := make(chan cliproxyexecutor.StreamChunk, 8)
	go func() {
		defer close(chunks)
		defer httpResp.Body.Close()

		sse := newSSEStream(conv)
		defer func() {
			recordKiroUsage(rec, sse.rawUsageJSON())
		}()
		pending := sse.start()
		var dec Decoder
		var translateParam any

		emitEvents := func(events []sseEvent) bool {
			if len(events) == 0 {
				return true
			}
			t0 := time.Now()
			rawLines := sseChunks(events)
			var outChunks [][]byte
			if responseFormat == to {
				outChunks = rawLines
			} else {
				for _, line := range rawLines {
					translated := sdktranslator.TranslateStream(ctx, to, responseFormat, req.Model, originalReq, claudePayload, line, &translateParam)
					outChunks = append(outChunks, translated...)
				}
			}
			rec.RecordTranslateDuration(time.Since(t0))
			for _, p := range outChunks {
				if len(p) == 0 {
					continue
				}
				select {
				case chunks <- cliproxyexecutor.StreamChunk{Payload: p}:
				case <-ctx.Done():
					return false
				}
			}
			return true
		}

		reader := bufio.NewReaderSize(httpResp.Body, 32*1024)
		buf := make([]byte, 32*1024)
		for {
			if ctx.Err() != nil {
				rec.RecordTerminalError("cancelled", "", ctx.Err().Error())
				return
			}
			n, errRead := reader.Read(buf)
			if n > 0 {
				for _, f := range dec.Feed(buf[:n]) {
					ev, errEv := DecodeEvent(f)
					if errEv != nil {
						rec.RecordUpstreamError(0, "upstream_stream_error", errEv.Error())
						rec.RecordTerminalError("upstream_stream_error", "upstream_stream_error", errEv.Error())
						select {
						case chunks <- cliproxyexecutor.StreamChunk{Err: statusError{code: http.StatusBadGateway, msg: errEv.Error()}}:
						case <-ctx.Done():
						}
						return
					}
					produced := sse.handle(ev)
					if sse.streamErr != nil {
						rec.RecordUpstreamError(0, sse.streamErr.Code, sse.streamErr.Error())
						rec.RecordTerminalError("upstream_stream_error", sse.streamErr.Code, sse.streamErr.Error())
						select {
						case chunks <- cliproxyexecutor.StreamChunk{Err: statusError{code: http.StatusBadGateway, msg: sse.streamErr.Error()}}:
						case <-ctx.Done():
						}
						return
					}
					if len(produced) > 0 && len(pending) > 0 {
						if !emitEvents(pending) {
							rec.RecordTerminalError("cancelled", "", context.Canceled.Error())
							return
						}
						pending = nil
					}
					if !emitEvents(produced) {
						rec.RecordTerminalError("cancelled", "", context.Canceled.Error())
						return
					}
				}
			}
			if errRead != nil {
				if errors.Is(errRead, io.EOF) {
					break
				}
				if ctx.Err() != nil {
					rec.RecordTerminalError("cancelled", "", ctx.Err().Error())
					return
				}
				rec.RecordTerminalError("transport_error", "", errRead.Error())
				select {
				case chunks <- cliproxyexecutor.StreamChunk{Err: errRead}:
				case <-ctx.Done():
				}
				return
			}
		}

		if errFin := dec.Finish(); errFin != nil {
			rec.RecordUpstreamError(0, "upstream_stream_error", errFin.Error())
			rec.RecordTerminalError("upstream_stream_error", "upstream_stream_error", errFin.Error())
			select {
			case chunks <- cliproxyexecutor.StreamChunk{Err: statusError{code: http.StatusBadGateway, msg: errFin.Error()}}:
			case <-ctx.Done():
			}
			return
		}

		tail := sse.finish()
		if sse.streamErr != nil {
			rec.RecordUpstreamError(0, sse.streamErr.Code, sse.streamErr.Error())
			rec.RecordTerminalError("upstream_stream_error", sse.streamErr.Code, sse.streamErr.Error())
			select {
			case chunks <- cliproxyexecutor.StreamChunk{Err: statusError{code: http.StatusBadGateway, msg: sse.streamErr.Error()}}:
			case <-ctx.Done():
			}
			return
		}
		if len(pending) > 0 {
			if !emitEvents(pending) {
				rec.RecordTerminalError("cancelled", "", context.Canceled.Error())
				return
			}
			pending = nil
		}
		if !emitEvents(tail) {
			rec.RecordTerminalError("cancelled", "", context.Canceled.Error())
			return
		}
	}()

	return &cliproxyexecutor.StreamResult{
		Headers: httpResp.Header.Clone(),
		Chunks:  chunks,
	}, nil
}

func generateRequest(cred Credential, conv convertedRequest, cfg config.PluginConfig) (hostapi.HTTPRequest, error) {
	u, err := generateURL(cred, cfg)
	if err != nil {
		return hostapi.HTTPRequest{}, err
	}
	payload := conv.Payload
	payload.ProfileArn = streamingProfileARN(cred)
	body, err := json.Marshal(payload)
	if err != nil {
		return hostapi.HTTPRequest{}, err
	}
	return hostapi.HTTPRequest{
		Method:  http.MethodPost,
		URL:     u,
		Headers: streamHeaders(cred, cfg),
		Body:    body,
	}, nil
}

// Refresh is disabled on data-plane execution; explicit refreshes use RefreshToken.
func (e *Executor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, statusError{code: http.StatusUnauthorized, msg: "implicit refresh disabled in sidecar"}
}

// CountTokens estimates input tokens locally using Kiro's Claude token counter.
func (e *Executor) CountTokens(_ context.Context, _ *coreauth.Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	var claude claudeRequest
	if err := json.Unmarshal(req.Payload, &claude); err != nil {
		return cliproxyexecutor.Response{}, statusError{code: http.StatusBadRequest, msg: err.Error()}
	}
	payload, _ := json.Marshal(map[string]int{"input_tokens": estimateRequestTokens(claude)})
	return cliproxyexecutor.Response{Payload: payload}, nil
}

// HttpRequest executes a raw credentialed HTTP request via Kiro's proxy transport.
func (e *Executor) HttpRequest(ctx context.Context, auth *coreauth.Auth, req *http.Request) (*http.Response, error) {
	if req == nil {
		return nil, statusError{code: http.StatusBadRequest, msg: "nil request"}
	}
	cred, _, err := credentialFromAuth(auth)
	if err != nil {
		return nil, err
	}
	clientCtx, err := contextWithAuthClient(ctx, auth)
	if err != nil {
		return nil, err
	}
	cloned := req.Clone(clientCtx)
	cloned.Header.Set("Authorization", "Bearer "+cred.bearerToken())
	if t := tokenType(cred); t != "" {
		cloned.Header.Set("tokentype", t)
	}
	return hostapi.ClientFromContext(clientCtx).Do(cloned)
}

func reasoningEffortFromRequest(ctx context.Context, opts cliproxyexecutor.Options) string {
	if opts.Headers != nil {
		if effort := strings.TrimSpace(opts.Headers.Get("X-PR-Reasoning-Effort")); effort != "" {
			return effort
		}
	}
	if ctx != nil {
		if getter, ok := ctx.Value("gin").(interface{ GetHeader(string) string }); ok && getter != nil {
			if effort := strings.TrimSpace(getter.GetHeader("X-PR-Reasoning-Effort")); effort != "" {
				return effort
			}
		}
	}
	return ""
}

func recordKiroUsage(rec *facts.Recorder, rawUsage json.RawMessage) {
	if rec == nil || len(rawUsage) == 0 {
		return
	}
	rec.RecordRawUsage("kiro.eventstream.usage", rawUsage)
}

func httpStatusForUpstream(up *UpstreamError, rawStatus int) int {
	if rawStatus > 0 {
		return rawStatus
	}
	if up == nil {
		return http.StatusBadGateway
	}
	switch up.Kind {
	case ErrTokenInvalid:
		return http.StatusUnauthorized
	case ErrQuotaExhausted:
		return http.StatusPaymentRequired
	case ErrForbidden:
		return http.StatusForbidden
	case ErrRateLimited:
		return http.StatusTooManyRequests
	case ErrBadRequest:
		return http.StatusBadRequest
	default:
		return http.StatusBadGateway
	}
}

// ProbeOutput is returned for Kiro account/model/quota/ban checks.
type ProbeOutput struct {
	OK                bool                 `json:"ok"`
	UpstreamStatus    int                  `json:"upstream_status"`
	UpstreamErrorCode string               `json:"upstream_error_code,omitempty"`
	UpstreamBody      string               `json:"upstream_body,omitempty"`
	ErrorKind         string               `json:"error_kind,omitempty"`
	RetryAfterMs      int64                `json:"retry_after_ms,omitempty"`
	AccountTier       string               `json:"account_tier,omitempty"`
	Email             string               `json:"email,omitempty"`
	Models            []string               `json:"models,omitempty"`
	UpstreamModels       []models.UpstreamModel `json:"-"`
	CatalogConfig        config.PluginConfig    `json:"-"`
	DiscoveredProfileArn string                 `json:"-"`
	QuotaJSON         map[string]any         `json:"quota_json,omitempty"`
	QuotaSnapshot     *facts.QuotaSnapshot `json:"quota_snapshot,omitempty"`
	RateLimitHeaders  map[string]string    `json:"rate_limit_headers,omitempty"`
}

// Probe performs real upstream Kiro ListAvailableModels + getUsageLimits checks via proxyURL.
func Probe(ctx context.Context, rawAuthJSON []byte, proxyURL string, errorRules []facts.ErrorRule) (ProbeOutput, error) {
	out := ProbeOutput{RateLimitHeaders: map[string]string{}}
	cred, _, err := decodeCredential(rawAuthJSON)
	if err != nil {
		return out, err
	}
	out.Email = cred.Email

	client, err := hostapi.BuildHTTPClient(proxyURL, 45*time.Second)
	if err != nil {
		return out, err
	}
	ctx = hostapi.WithHTTPClient(ctx, client)
	cfg := config.Get()

	// 0. Discover missing enterprise profileArn before calling management APIs.
	if effectiveProfileARN(cred) == "" && enterpriseAccount(cred) {
		if resolved, pErr := resolveEnterpriseProfileCtx(ctx, cred, cfg); pErr == nil && effectiveProfileARN(resolved) != "" {
			cred.ProfileArn = resolved.ProfileArn
			out.DiscoveredProfileArn = resolved.ProfileArn
		}
	}

	// 1. Quota / Ban / Identity check via getUsageLimits?isEmailRequired=true
	if cred.AuthMethod != AuthMethodAPIKey {
		limits, qResp, qErr := FetchUsageLimits(ctx, cred, cfg)
		if qErr != nil && qResp != nil &&
			((qResp.StatusCode == http.StatusBadRequest && strings.Contains(string(qResp.Body), "Invalid profileArn")) ||
				(qResp.StatusCode == http.StatusForbidden && !isAccountBlocked(&UpstreamError{Status: qResp.StatusCode, Kind: ErrForbidden, Body: string(qResp.Body)}))) &&
			effectiveProfileARN(cred) == "" && cred.AuthMethod == AuthMethodIDC {
			if resolved, pErr := discoverProfileCtx(ctx, cred, cfg); pErr == nil && effectiveProfileARN(resolved) != "" {
				cred.ProfileArn = resolved.ProfileArn
				out.DiscoveredProfileArn = resolved.ProfileArn
				limits, qResp, qErr = FetchUsageLimits(ctx, cred, cfg)
			}
		}
		if qResp != nil {
			out.UpstreamStatus = qResp.StatusCode
			out.UpstreamBody = string(qResp.Body)
			for k, v := range facts.ExtractRateLimitHeaders(qResp.Headers) {
				out.RateLimitHeaders[k] = v
			}
		}
		if qErr != nil {
			out.OK = false
			out.UpstreamErrorCode = kiroErrorCode(qErr, out.UpstreamBody)
			out.ErrorKind, out.RetryAfterMs = facts.ClassifyError("kiro", out.UpstreamStatus, out.UpstreamErrorCode, []byte(out.UpstreamBody), out.RateLimitHeaders, errorRules)
			return out, nil
		}
		if limits != nil {
			if limits.SubscriptionInfo != nil {
				out.AccountTier = strings.TrimSpace(limits.SubscriptionInfo.SubscriptionTitle)
			}
			if limits.UserInfo != nil && strings.TrimSpace(limits.UserInfo.Email) != "" {
				out.Email = strings.TrimSpace(limits.UserInfo.Email)
			}
			if limits.Raw != nil {
				out.QuotaJSON = limits.Raw
			}
			out.QuotaSnapshot = buildKiroQuotaSnapshot(limits)
		}
	}

	// 2. Live model list check via ListAvailableModels
	upstreamModels, mResp, mErr := FetchModelCatalog(ctx, cred, cfg)
	if mResp != nil {
		if mResp.StatusCode != http.StatusOK || out.UpstreamStatus == 0 {
			out.UpstreamStatus = mResp.StatusCode
			out.UpstreamBody = string(mResp.Body)
		}
		for k, v := range facts.ExtractRateLimitHeaders(mResp.Headers) {
			out.RateLimitHeaders[k] = v
		}
	}
	if mErr != nil {
		out.OK = false
		out.UpstreamErrorCode = kiroErrorCode(mErr, out.UpstreamBody)
		out.ErrorKind, out.RetryAfterMs = facts.ClassifyError("kiro", out.UpstreamStatus, out.UpstreamErrorCode, []byte(out.UpstreamBody), out.RateLimitHeaders, errorRules)
		return out, nil
	}

	seen := make(map[string]struct{}, len(upstreamModels))
	ids := make([]string, 0, len(upstreamModels))
	for _, m := range upstreamModels {
		if id := strings.TrimSpace(m.ModelID); id != "" {
			if _, ok := seen[id]; !ok {
				seen[id] = struct{}{}
				ids = append(ids, id)
			}
		}
	}
	sort.Strings(ids)
	out.Models = ids
	out.UpstreamModels = upstreamModels
	out.CatalogConfig = cfg
	out.OK = true
	return out, nil
}

func buildKiroQuotaSnapshot(limits *UsageLimitsResponse) *facts.QuotaSnapshot {
	if limits == nil || len(limits.UsageBreakdownList) == 0 {
		return nil
	}
	var used, limit float64
	var baseUsed, baseLimit float64
	var trialUsedTotal, trialLimitTotal float64
	var trialExpiresAt int64
	var freeTrialActive bool
	var bonuses []map[string]any
	var resetAt int64
	var fallbackResetAt int64
	for _, it := range limits.UsageBreakdownList {
		if itemUsed := preferredQuotaValue(it.Used, it.UsedCoarse); itemUsed > 0 {
			used += itemUsed
			baseUsed += itemUsed
		}
		if itemLimit := preferredQuotaValue(it.Limit, it.LimitCoarse); itemLimit > 0 {
			limit += itemLimit
			baseLimit += itemLimit
		}
		if r := normalizeKiroResetUnix(it.NextDateReset); r > 0 && (resetAt == 0 || r < resetAt) {
			resetAt = r
		}
		if t := it.FreeTrialInfo; t != nil && strings.EqualFold(strings.TrimSpace(t.Status), quotaActive) {
			freeTrialActive = true
			if trialUsed := preferredQuotaValue(t.Used, t.UsedCoarse); trialUsed > 0 {
				used += trialUsed
				trialUsedTotal += trialUsed
			}
			if trialLimit := preferredQuotaValue(t.Limit, t.LimitCoarse); trialLimit > 0 {
				limit += trialLimit
				trialLimitTotal += trialLimit
			}
			if r := normalizeKiroResetUnix(t.Expiry); r > 0 {
				if trialExpiresAt == 0 || r < trialExpiresAt {
					trialExpiresAt = r
				}
				if fallbackResetAt == 0 || r < fallbackResetAt {
					fallbackResetAt = r
				}
			}
		}
		for _, b := range it.Bonuses {
			if strings.EqualFold(strings.TrimSpace(b.Status), quotaActive) {
				bonusUsed := max(0, preferredQuotaValue(b.UsedPrecise, b.Used))
				bonusLimit := max(0, preferredQuotaValue(b.LimitPrec, b.Limit))
				used += bonusUsed
				limit += bonusLimit
				entry := map[string]any{
					"used":  roundKiroCredit(bonusUsed),
					"limit": roundKiroCredit(bonusLimit),
				}
				if name := strings.TrimSpace(b.DisplayName); name != "" {
					entry["display_name"] = name
				}
				if r := normalizeKiroResetUnix(b.ExpiresAt); r > 0 {
					entry["expires_at"] = r
					if fallbackResetAt == 0 || r < fallbackResetAt {
						fallbackResetAt = r
					}
				}
				bonuses = append(bonuses, entry)
			}
		}
	}
	if resetAt == 0 {
		resetAt = normalizeKiroResetUnix(limits.NextDateReset)
	}
	if resetAt == 0 {
		resetAt = fallbackResetAt
	}
	if limit <= 0 && used <= 0 {
		return &facts.QuotaSnapshot{
			SchemaVersion: 1,
			Authoritative: true,
			Windows:       []facts.QuotaWindow{},
		}
	}
	var usedPercent float64
	if limit > 0 {
		usedPercent = facts.ClampPercent((used / limit) * 100.0)
	} else {
		usedPercent = 100.0
	}
	remainingPercent := facts.ClampPercent(100.0 - usedPercent)
	exhausted := remainingPercent <= 0
	status := "OK"
	if exhausted {
		status = "EXHAUSTED"
	}
	detail := map[string]any{
		"unit":      "credits",
		"used":      roundKiroCredit(used),
		"limit":     roundKiroCredit(limit),
		"remaining": roundKiroCredit(limit - used),
	}
	if baseLimit > 0 || baseUsed > 0 {
		detail["base"] = map[string]any{
			"used":  roundKiroCredit(baseUsed),
			"limit": roundKiroCredit(baseLimit),
		}
	}
	if freeTrialActive {
		ft := map[string]any{
			"used":  roundKiroCredit(trialUsedTotal),
			"limit": roundKiroCredit(trialLimitTotal),
		}
		if trialExpiresAt > 0 {
			ft["expires_at"] = trialExpiresAt
		}
		detail["free_trial"] = ft
	}
	if len(bonuses) > 0 {
		detail["bonuses"] = bonuses
	}
	return &facts.QuotaSnapshot{
		SchemaVersion: 1,
		Authoritative: true,
		Windows: []facts.QuotaWindow{
			{
				WindowCode:        "30d",
				DurationMinutes:   43200,
				UsedPercent:       usedPercent,
				RemainingPercent:  remainingPercent,
				ResetAt:           resetAt,
				Status:            status,
				ThresholdExceeded: exhausted,
				Detail:            detail,
			},
		},
	}
}

func roundKiroCredit(v float64) float64 {
	if v <= 0 {
		return 0
	}
	return math.Round(v*1e6) / 1e6
}

func normalizeKiroResetUnix(raw float64) int64 {
	if math.IsNaN(raw) || math.IsInf(raw, 0) || raw <= 0 {
		return 0
	}
	v := int64(raw)
	if v > 1_000_000_000_000 {
		v = v / 1000
	}
	return v
}

// RefreshOutput is returned by explicit Kiro token refresh.
type RefreshOutput struct {
	OK                bool              `json:"ok"`
	AccessToken       string            `json:"access_token,omitempty"`
	RefreshToken      string            `json:"refresh_token,omitempty"`
	ExpiresAtUnix     int64             `json:"expires_at_unix,omitempty"`
	UpdatedAuthJSON   map[string]any    `json:"updated_auth_json,omitempty"`
	UpstreamStatus    int               `json:"upstream_status,omitempty"`
	UpstreamErrorCode string            `json:"upstream_error_code,omitempty"`
	UpstreamBody      string            `json:"upstream_body,omitempty"`
	ErrorKind         string            `json:"error_kind,omitempty"`
	RetryAfterMs      int64             `json:"retry_after_ms,omitempty"`
	RateLimitHeaders  map[string]string `json:"rate_limit_headers,omitempty"`
	Error             string            `json:"error,omitempty"`
}

// RefreshToken explicitly refreshes a Kiro credential via proxyURL.
func RefreshToken(ctx context.Context, rawAuthJSON []byte, proxyURL string, errorRules []facts.ErrorRule) (RefreshOutput, error) {
	out := RefreshOutput{RateLimitHeaders: map[string]string{}}
	cred, fields, err := decodeCredential(rawAuthJSON)
	if err != nil {
		return out, err
	}
	client, err := hostapi.BuildHTTPClient(proxyURL, 45*time.Second)
	if err != nil {
		return out, err
	}
	ctx = hostapi.WithHTTPClient(ctx, client)

	now := time.Now().UTC()
	cfg := config.Get()
	updated, resp, errRefresh := RefreshCredentialCtx(ctx, cred, cfg, now)
	if resp != nil {
		out.UpstreamStatus = resp.StatusCode
		out.UpstreamBody = string(resp.Body)
		out.RateLimitHeaders = facts.ExtractRateLimitHeaders(resp.Headers)
	}
	if errRefresh != nil {
		out.OK = false
		out.UpstreamErrorCode = kiroErrorCode(errRefresh, out.UpstreamBody)
		out.Error = errRefresh.Error()
		out.ErrorKind, out.RetryAfterMs = facts.ClassifyError("kiro", out.UpstreamStatus, out.UpstreamErrorCode, []byte(out.UpstreamBody), out.RateLimitHeaders, errorRules)
		return out, nil
	}

	// Recover missing enterprise profileArn during refresh without discarding a rotated token.
	if effectiveProfileARN(updated) == "" && (enterpriseAccount(updated) || (updated.AuthMethod == AuthMethodIDC && strings.TrimSpace(updated.Provider) == "")) {
		if resolved, pErr := discoverProfileCtx(ctx, updated, cfg); pErr == nil && effectiveProfileARN(resolved) != "" {
			updated.ProfileArn = resolved.ProfileArn
		}
	}

	mergedBytes, errMerge := mergeCredential(fields, updated)
	if errMerge != nil {
		return out, errMerge
	}
	var updatedMap map[string]any
	if errDec := json.Unmarshal(mergedBytes, &updatedMap); errDec != nil {
		return out, errDec
	}

	var expiresAtUnix int64
	if t, errTime := time.Parse(time.RFC3339, updated.ExpiresAt); errTime == nil {
		expiresAtUnix = t.Unix()
	}

	out.OK = true
	out.AccessToken = updated.AccessToken
	out.RefreshToken = updated.RefreshToken
	out.ExpiresAtUnix = expiresAtUnix
	out.UpdatedAuthJSON = updatedMap
	return out, nil
}

func kiroErrorCode(err error, body string) string {
	if code := facts.ExtractErrorCode([]byte(body)); code != "" {
		return code
	}
	if isAccountBlocked(err) {
		return "account_blocked"
	}
	var up *UpstreamError
	if errors.As(err, &up) {
		switch up.Kind {
		case ErrTokenInvalid:
			return "token_invalid"
		case ErrQuotaExhausted:
			return "quota_exhausted"
		case ErrForbidden:
			return "forbidden"
		case ErrRateLimited:
			return "rate_limited"
		case ErrBadRequest:
			return "bad_request"
		default:
			if up.Status > 0 {
				return "http_" + strconv.Itoa(up.Status)
			}
		}
	}
	if errors.Is(err, ErrInvalidGrant) {
		return "invalid_grant"
	}
	return ""
}
