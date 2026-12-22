package facts

import (
	"bytes"
	"context"
	"encoding/json"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
)

type recorderContextKey struct{}
type inferenceRequestKey struct{}

// WithInferenceRequest marks the generation call so ancillary requests cannot
// overwrite the endpoint shown in its usage receipt.
func WithInferenceRequest(ctx context.Context) context.Context {
	return context.WithValue(ctx, inferenceRequestKey{}, true)
}

func IsInferenceRequest(ctx context.Context) bool {
	return ctx.Value(inferenceRequestKey{}) == true
}

// ContextWithRecorder attaches a FactsRecorder to ctx.
func ContextWithRecorder(ctx context.Context, r *Recorder) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if r == nil {
		return ctx
	}
	return context.WithValue(ctx, recorderContextKey{}, r)
}

const ginRecorderKey = "pr_facts_recorder"

// GinRecorderKey returns the Gin context key used to propagate Recorder across GetContextWithCancel.
func GinRecorderKey() string { return ginRecorderKey }

// RecorderFromContext returns the FactsRecorder attached to ctx or its embedded Gin context.
func RecorderFromContext(ctx context.Context) *Recorder {
	if ctx == nil {
		return nil
	}
	if r, ok := ctx.Value(recorderContextKey{}).(*Recorder); ok && r != nil {
		return r
	}
	if getter, ok := ctx.Value("gin").(interface{ Get(string) (any, bool) }); ok && getter != nil {
		if raw, exists := getter.Get(ginRecorderKey); exists {
			if r, okRec := raw.(*Recorder); okRec && r != nil {
				return r
			}
		}
	}
	return nil
}

// UsageFacts holds ancillary non-usageMetadata counters observed alongside upstream usage.
type UsageFacts struct {
	SearchQueries int64 `json:"search_queries,omitempty"`
}

// ObservedThinking records the effective thinking configuration sent upstream.
// A non-nil empty struct serializes as {} to represent upstream default behavior.
type ObservedThinking struct {
	Mode         string `json:"mode,omitempty"`
	BudgetTokens *int64 `json:"budget_tokens,omitempty"`
}

// InferenceHTTP records the actual upstream generation exchange.
type InferenceHTTP struct {
	URL                 string            `json:"url"`
	Method              string            `json:"method"`
	Status              int               `json:"status,omitempty"`
	HTTPVersion         string            `json:"http_version,omitempty"`
	ResponseContentType string            `json:"response_content_type,omitempty"`
	SentModel           string            `json:"sent_model,omitempty"`
	Thinking            *ObservedThinking `json:"thinking,omitempty"`
}

// Snapshot is the JSON payload returned by GET /internal/requests/{request_id}/facts.
type Snapshot struct {
	InferenceHTTP         *InferenceHTTP    `json:"inference_http,omitempty"`
	RequestID             string            `json:"request_id"`
	AuthID                string            `json:"auth_id"`
	UpstreamStatus        int               `json:"upstream_status"`
	UpstreamErrorCode     string            `json:"upstream_error_code,omitempty"`
	UpstreamErrorBody     string            `json:"upstream_error_body"`
	UpstreamResponseModel string            `json:"upstream_response_model"`
	ServiceTier           string            `json:"service_tier"`
	TerminalState         string            `json:"terminal_state"`
	ErrorKind             string            `json:"error_kind,omitempty"`
	RetryAfterMs          int64             `json:"retry_after_ms,omitempty"`
	UsageObserved         bool              `json:"usage_observed"`
	RawUsageFormat        string            `json:"raw_usage_format,omitempty"`
	RawUsage              json.RawMessage   `json:"raw_usage,omitempty"`
	Usage                 UsageFacts        `json:"usage"`
	RateLimitHeaders      map[string]string `json:"rate_limit_headers"`
	CPATranslateMs        int64             `json:"cpa_translate_ms"`
	UpstreamTTFBMs        int64             `json:"upstream_ttfb_ms"`
}

// Recorder accumulates raw upstream execution facts for a single request.
type Recorder struct {
	mu           sync.Mutex
	requestStart time.Time
	provider     string
	errorRules   []ErrorRule
	translateNs  int64
	snap         Snapshot
	finalized    bool
	done         chan struct{}
	doneOnce     sync.Once
}

// NewRecorder creates a Recorder initialized for requestID and authID.
func NewRecorder(requestID, authID string, provider string, errorRules []ErrorRule) *Recorder {
	var rulesCopy []ErrorRule
	if len(errorRules) > 0 {
		rulesCopy = make([]ErrorRule, len(errorRules))
		copy(rulesCopy, errorRules)
	}
	return &Recorder{
		requestStart: time.Now(),
		provider:     strings.ToLower(strings.TrimSpace(provider)),
		errorRules:   rulesCopy,
		done:         make(chan struct{}),
		snap: Snapshot{
			RequestID:        requestID,
			AuthID:           authID,
			RateLimitHeaders: map[string]string{},
		},
	}
}

// RecordTranslateDuration adds translation time spent inside CPA.
func (r *Recorder) RecordTranslateDuration(d time.Duration) {
	if r == nil || d <= 0 {
		return
	}
	r.mu.Lock()
	r.translateNs += d.Nanoseconds()
	r.snap.CPATranslateMs = r.translateNs / int64(time.Millisecond)
	r.mu.Unlock()
}

// RecordInferenceHTTP captures the attempted destination and the response, when received.
func (r *Recorder) RecordInferenceHTTP(req *http.Request, resp *http.Response) {
	if r == nil || req == nil || req.URL == nil {
		return
	}
	target := url.URL{Scheme: req.URL.Scheme, Host: req.URL.Host, Path: req.URL.Path, RawPath: req.URL.RawPath}
	r.mu.Lock()
	if r.snap.InferenceHTTP == nil {
		r.snap.InferenceHTTP = &InferenceHTTP{}
	}
	r.snap.InferenceHTTP.URL = target.String()
	r.snap.InferenceHTTP.Method = req.Method
	if resp != nil {
		r.snap.InferenceHTTP.Status = resp.StatusCode
		r.snap.InferenceHTTP.HTTPVersion = resp.Proto
		r.snap.InferenceHTTP.ResponseContentType, _, _ = mime.ParseMediaType(resp.Header.Get("Content-Type"))
	}
	r.mu.Unlock()
}

// RecordInferencePayload records the actual outbound model and thinking config sent upstream,
// merging cleanly with RecordInferenceHTTP regardless of call order.
func (r *Recorder) RecordInferencePayload(sentModel string, thinking *ObservedThinking) {
	if r == nil {
		return
	}
	sentModel = strings.TrimSpace(sentModel)
	var thinkingCopy *ObservedThinking
	if thinking != nil {
		cp := ObservedThinking{Mode: strings.TrimSpace(thinking.Mode)}
		if thinking.BudgetTokens != nil {
			v := *thinking.BudgetTokens
			cp.BudgetTokens = &v
		}
		thinkingCopy = &cp
	}
	r.mu.Lock()
	if r.snap.InferenceHTTP == nil {
		r.snap.InferenceHTTP = &InferenceHTTP{}
	}
	if sentModel != "" {
		r.snap.InferenceHTTP.SentModel = sentModel
	}
	if thinkingCopy != nil {
		r.snap.InferenceHTTP.Thinking = thinkingCopy
	}
	r.mu.Unlock()
}

// RecordUpstreamMeta stores upstream HTTP status, TTFB, and rate-limit headers.
func (r *Recorder) RecordUpstreamMeta(status int, headers http.Header, ttfb time.Duration) {
	if r == nil {
		return
	}
	rlHeaders := ExtractRateLimitHeaders(headers)
	r.mu.Lock()
	defer r.mu.Unlock()
	if status > 0 {
		r.snap.UpstreamStatus = status
	}
	if ttfb > 0 && r.snap.UpstreamTTFBMs == 0 {
		r.snap.UpstreamTTFBMs = ttfb.Milliseconds()
	}
	for k, v := range rlHeaders {
		r.snap.RateLimitHeaders[k] = v
	}
}

// UpdateTTFB sets upstream TTFB if not yet set or when first body byte arrives.
func (r *Recorder) UpdateTTFB(ttfb time.Duration) {
	if r == nil || ttfb <= 0 {
		return
	}
	r.mu.Lock()
	r.snap.UpstreamTTFBMs = ttfb.Milliseconds()
	r.mu.Unlock()
}

// RecordUpstreamError records a raw upstream error status, code, and body.
func (r *Recorder) RecordUpstreamError(status int, code, body string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if status > 0 {
		r.snap.UpstreamStatus = status
	}
	if code != "" {
		r.snap.UpstreamErrorCode = code
	} else if body != "" && r.snap.UpstreamErrorCode == "" {
		r.snap.UpstreamErrorCode = ExtractErrorCode([]byte(body))
	}
	if body != "" {
		r.snap.UpstreamErrorBody = body
	}
}

// RecordFallbackUpstreamError records status/code/body only when not already captured
// from the raw upstream HTTP response, preventing wrapped Go errors from overwriting raw JSON bodies.
func (r *Recorder) RecordFallbackUpstreamError(status int, code, body string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if status > 0 && r.snap.UpstreamStatus == 0 {
		r.snap.UpstreamStatus = status
	}
	if code != "" && r.snap.UpstreamErrorCode == "" {
		r.snap.UpstreamErrorCode = code
	} else if body != "" && r.snap.UpstreamErrorCode == "" {
		r.snap.UpstreamErrorCode = ExtractErrorCode([]byte(body))
	}
	if body != "" && r.snap.UpstreamErrorBody == "" {
		r.snap.UpstreamErrorBody = body
	}
}

// RecordResponseModel updates the upstream response model if non-empty.
func (r *Recorder) RecordResponseModel(model string) {
	model = strings.TrimSpace(model)
	if r == nil || model == "" {
		return
	}
	r.mu.Lock()
	r.snap.UpstreamResponseModel = model
	r.mu.Unlock()
}

// RecordServiceTier updates the upstream response service tier if non-empty.
func (r *Recorder) RecordServiceTier(tier string) {
	tier = strings.TrimSpace(tier)
	if r == nil || tier == "" {
		return
	}
	r.mu.Lock()
	r.snap.ServiceTier = tier
	r.mu.Unlock()
}

// RecordRawUsage records verbatim upstream usage JSON and its upstream format identifier.
func (r *Recorder) RecordRawUsage(format string, raw []byte) {
	format = strings.TrimSpace(format)
	trimmed := bytes.TrimSpace(raw)
	if r == nil || format == "" || len(trimmed) == 0 || trimmed[0] != '{' || !ojson.ValidBytes(trimmed) {
		return
	}
	copied := make([]byte, len(trimmed))
	copy(copied, trimmed)
	r.mu.Lock()
	r.snap.RawUsageFormat = format
	r.snap.RawUsage = json.RawMessage(copied)
	r.snap.UsageObserved = true
	r.mu.Unlock()
}

// RecordTerminalError marks terminal state when execution fails before or during upstream.
func (r *Recorder) RecordTerminalError(state, code, body string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if state != "" {
		r.snap.TerminalState = state
	}
	if code != "" && r.snap.UpstreamErrorCode == "" {
		r.snap.UpstreamErrorCode = code
	}
	if body != "" && r.snap.UpstreamErrorBody == "" {
		r.snap.UpstreamErrorBody = body
	}
}

// Finalize locks in terminal_state and error classification if not already determined.
func (r *Recorder) Finalize(httpStatus int, err error, ctxErr error) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer func() {
		r.mu.Unlock()
		r.doneOnce.Do(func() {
			if r.done != nil {
				close(r.done)
			}
		})
	}()
	if r.finalized {
		return
	}
	r.finalized = true
	if r.snap.TerminalState == "" {
		switch {
		case ctxErr != nil:
			r.snap.TerminalState = "cancelled"
		case r.snap.UpstreamStatus >= 400:
			r.snap.TerminalState = "upstream_error"
		case err != nil:
			if r.snap.UpstreamStatus > 0 {
				r.snap.TerminalState = "upstream_error"
			} else {
				r.snap.TerminalState = "transport_error"
			}
			if r.snap.UpstreamErrorBody == "" {
				r.snap.UpstreamErrorBody = err.Error()
			}
		case httpStatus >= 500 && r.snap.UpstreamStatus == 0:
			r.snap.TerminalState = "internal_error"
		case httpStatus >= 400 && r.snap.UpstreamStatus == 0:
			r.snap.TerminalState = "internal_error"
		default:
			r.snap.TerminalState = "completed"
		}
	}
	if r.snap.TerminalState == "upstream_error" || r.snap.TerminalState == "upstream_stream_error" || r.snap.UpstreamStatus >= 400 {
		kind, retryMs := ClassifyError(r.provider, r.snap.UpstreamStatus, r.snap.UpstreamErrorCode, []byte(r.snap.UpstreamErrorBody), r.snap.RateLimitHeaders, r.errorRules)
		if kind != "" && r.snap.ErrorKind == "" {
			r.snap.ErrorKind = kind
		}
		if retryMs > 0 && r.snap.RetryAfterMs == 0 {
			r.snap.RetryAfterMs = retryMs
		}
	}
}

// Snapshot returns a copy of the current recorded facts.
func (r *Recorder) Snapshot() Snapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.snap
	if r.snap.InferenceHTTP != nil {
		ih := *r.snap.InferenceHTTP
		if ih.Thinking != nil {
			th := *ih.Thinking
			if th.BudgetTokens != nil {
				v := *th.BudgetTokens
				th.BudgetTokens = &v
			}
			ih.Thinking = &th
		}
		out.InferenceHTTP = &ih
	}
	rl := make(map[string]string, len(r.snap.RateLimitHeaders))
	for k, v := range r.snap.RateLimitHeaders {
		rl[k] = v
	}
	out.RateLimitHeaders = rl
	if len(r.snap.RawUsage) > 0 {
		copied := make([]byte, len(r.snap.RawUsage))
		copy(copied, r.snap.RawUsage)
		out.RawUsage = json.RawMessage(copied)
	}
	return out
}

// ObserveUpstreamJSON reads a complete upstream response or assembled SSE event
// before response translation changes the model name or accounting fields.
func (r *Recorder) ObserveUpstreamJSON(payload []byte) {
	if r == nil {
		return
	}
	root := ojson.ParseBytes(payload)
	if !root.Exists() {
		return
	}
	resp := root.Get("response")
	if !resp.Exists() {
		resp = root
	}

	if model := strings.TrimSpace(resp.Get("modelVersion").String()); model != "" {
		r.RecordResponseModel(model)
	} else if model = strings.TrimSpace(resp.Get("model").String()); model != "" {
		r.RecordResponseModel(model)
	}

	for _, path := range []string{"service_tier", "serviceTier"} {
		if tier := strings.TrimSpace(resp.Get(path).String()); tier != "" {
			r.RecordServiceTier(tier)
			break
		}
	}

	// Gemini/Antigravity usageMetadata (preserve verbatim upstream JSON)
	if um := resp.Get("usageMetadata"); um.Exists() && um.IsObject() {
		rawUM := bytes.TrimSpace([]byte(um.Raw))
		var queries int64
		if cands := resp.Get("candidates"); cands.IsArray() {
			for _, cand := range cands.Array() {
				if gm := cand.Get("groundingMetadata"); gm.Exists() {
					if wsq := gm.Get("webSearchQueries"); wsq.IsArray() {
						queries += int64(len(wsq.Array()))
					}
				}
			}
		}
		if len(rawUM) > 0 && rawUM[0] == '{' && ojson.ValidBytes(rawUM) {
			copied := make([]byte, len(rawUM))
			copy(copied, rawUM)
			r.mu.Lock()
			if queries > 0 {
				r.snap.Usage.SearchQueries = queries
			}
			r.snap.UsageObserved = true
			r.snap.RawUsageFormat = "google.gemini.usage_metadata"
			r.snap.RawUsage = json.RawMessage(copied)
			r.mu.Unlock()
		}
	}

	// Mid-stream SSE JSON errors (Google/OpenAI/Claude style)
	errNode := root.Get("error")
	hasErrorNode := errNode.Exists() && errNode.Type != ojson.Null
	isErrorEvent := strings.EqualFold(strings.TrimSpace(root.Get("type").String()), "error")
	if hasErrorNode || isErrorEvent {
		var code string
		var errStatus int
		if hasErrorNode {
			code = firstNonEmptyString(errNode.Get("code").String(), errNode.Get("status").String(), errNode.Get("type").String(), errNode.Get("error").String())
			if code == "" && errNode.Type == ojson.String {
				code = strings.TrimSpace(errNode.String())
			}
			if c := errNode.Get("code"); c.Exists() && c.Type == ojson.Number {
				if n := int(c.Int()); n >= 400 && n <= 599 {
					errStatus = n
				}
			}
		}
		if code == "" {
			code = firstNonEmptyString(root.Get("code").String(), root.Get("status").String())
		}
		r.RecordUpstreamError(errStatus, code, string(payload))
		r.RecordTerminalError("upstream_stream_error", code, string(payload))
	}
}

// Store keeps recorded request facts in memory until popped by request_id.
type Store struct {
	mu    sync.Mutex
	items map[string]*Recorder
}

// NewStore creates an empty in-memory facts store.
func NewStore() *Store {
	return &Store{items: make(map[string]*Recorder)}
}

// Start registers a new Recorder for requestID and authID with active provider and error-rules.
func (s *Store) Start(requestID, authID, provider string, errorRules []ErrorRule) *Recorder {
	rec := NewRecorder(requestID, authID, provider, errorRules)
	s.mu.Lock()
	s.items[requestID] = rec
	s.mu.Unlock()
	return rec
}

// Pop waits for Finalize to complete (or ctx cancellation), removes the entry, and returns the facts snapshot.
func (s *Store) Pop(ctx context.Context, requestID string) (Snapshot, bool) {
	s.mu.Lock()
	rec, ok := s.items[requestID]
	if ok {
		delete(s.items, requestID)
	}
	s.mu.Unlock()
	if !ok || rec == nil {
		return Snapshot{}, false
	}
	if rec.done != nil {
		select {
		case <-rec.done:
		case <-ctx.Done():
		}
	}
	return rec.Snapshot(), true
}

// ExtractRateLimitHeaders extracts rate-limit and retry headers case-insensitively.
func ExtractRateLimitHeaders(h http.Header) map[string]string {
	out := map[string]string{}
	for k, vals := range h {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk == "retry-after" ||
			lk == "retry-after-ms" ||
			strings.HasPrefix(lk, "x-ratelimit-") ||
			strings.HasPrefix(lk, "ratelimit-") ||
			strings.HasPrefix(lk, "anthropic-ratelimit-") ||
			strings.HasPrefix(lk, "x-rate-limit-") {
			if len(vals) > 0 {
				out[lk] = strings.Join(vals, ", ")
			}
		}
	}
	return out
}

// ExtractErrorCode extracts an upstream error code/type/status from a JSON body if present.
func ExtractErrorCode(body []byte) string {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || !ojson.ValidBytes(trimmed) {
		return ""
	}
	root := ojson.ParseBytes(trimmed)
	if errNode := root.Get("error"); errNode.Exists() {
		if code := firstNonEmptyString(
			errNode.Get("code").String(),
			errNode.Get("status").String(),
			errNode.Get("type").String(),
			errNode.Get("error").String(),
		); code != "" {
			return code
		}
	}
	return firstNonEmptyString(
		root.Get("code").String(),
		root.Get("error").String(),
		root.Get("__type").String(),
		root.Get("status").String(),
	)
}

func firstNonEmptyString(values ...string) string {
	for _, v := range values {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}
