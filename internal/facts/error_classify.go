package facts

import (
	"bytes"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/MoeForge/moego/regexp"
)

// Standard closed error_kind vocabulary aligned with Worker AttestedWorkerApiStatus.
const (
	ErrorKindCredentialInvalid     = "credential_invalid"
	ErrorKindCredentialExpired     = "credential_expired"
	ErrorKindCredentialRevoked     = "credential_revoked"
	ErrorKindCredentialInvalidated = "credential_invalidated"
	ErrorKindAuthFailed            = "auth_failed"
	ErrorKindAccountSuspended      = "account_suspended"
	ErrorKindPermissionDenied      = "permission_denied"
	ErrorKindQuotaExceeded         = "quota_exceeded"
	ErrorKindPaymentRequired       = "payment_required"
	ErrorKindRateLimited           = "rate_limited"
	ErrorKindConcurrencyLimited    = "concurrency_limited"
	ErrorKindModelNotFound         = "model_not_found"
	ErrorKindModelUnsupported      = "model_unsupported"
	ErrorKindModelAccessDenied     = "model_access_denied"
	ErrorKindServerOverloaded      = "server_overloaded"
	ErrorKindServerFailed          = "server_failed"
	ErrorKindRegionUnavailable     = "region_unavailable"
	ErrorKindContentPolicy         = "content_policy_violation"
	ErrorKindContextLengthExceeded = "context_length_exceeded"
	ErrorKindRequestMalformed      = "request_malformed"
)

var validErrorKinds = map[string]struct{}{
	ErrorKindCredentialInvalid:     {},
	ErrorKindCredentialExpired:     {},
	ErrorKindCredentialRevoked:     {},
	ErrorKindCredentialInvalidated: {},
	ErrorKindAuthFailed:            {},
	ErrorKindAccountSuspended:      {},
	ErrorKindPermissionDenied:      {},
	ErrorKindQuotaExceeded:         {},
	ErrorKindPaymentRequired:       {},
	ErrorKindRateLimited:           {},
	ErrorKindConcurrencyLimited:    {},
	ErrorKindModelNotFound:         {},
	ErrorKindModelUnsupported:      {},
	ErrorKindModelAccessDenied:     {},
	ErrorKindServerOverloaded:      {},
	ErrorKindServerFailed:          {},
	ErrorKindRegionUnavailable:     {},
	ErrorKindContentPolicy:         {},
	ErrorKindContextLengthExceeded: {},
	ErrorKindRequestMalformed:      {},
}

// IsValidErrorKind reports whether kind is in the closed error_kind vocabulary.
func IsValidErrorKind(kind string) bool {
	_, ok := validErrorKinds[strings.TrimSpace(kind)]
	return ok
}

// ErrorRule defines a Relay-pushed YAML override rule for classifying upstream errors.
type ErrorRule struct {
	Provider      string         `yaml:"provider" json:"provider"`
	HTTPStatus    int            `yaml:"http_status" json:"http_status"`
	ErrorCode     string         `yaml:"error_code" json:"error_code"`
	BodyContains  string         `yaml:"body_contains" json:"body_contains"`
	BodyRegex     string         `yaml:"body_regex,omitempty" json:"body_regex,omitempty"`
	ErrorKind     string         `yaml:"error_kind" json:"error_kind"`
	RetryAfterMs  *int64         `yaml:"retry_after_ms,omitempty" json:"retry_after_ms,omitempty"`
	compiledRegex *regexp.Regexp `yaml:"-" json:"-"`
}

// ValidateErrorRule checks that a YAML error-rule entry is well-formed.
func ValidateErrorRule(r ErrorRule) error {
	_, err := compileErrorRule(r)
	return err
}

// CompileErrorRules validates and compiles a slice of YAML error-rules.
func CompileErrorRules(rules []ErrorRule) ([]ErrorRule, error) {
	if len(rules) == 0 {
		return nil, nil
	}
	compiled := make([]ErrorRule, len(rules))
	for i, r := range rules {
		cr, err := compileErrorRule(r)
		if err != nil {
			return nil, fmt.Errorf("error-rules[%d]: %w", i, err)
		}
		compiled[i] = cr
	}
	return compiled, nil
}

func compileErrorRule(r ErrorRule) (ErrorRule, error) {
	kind := strings.TrimSpace(r.ErrorKind)
	if !IsValidErrorKind(kind) {
		return ErrorRule{}, fmt.Errorf("invalid error_kind %q", r.ErrorKind)
	}
	if r.HTTPStatus < 0 {
		return ErrorRule{}, fmt.Errorf("negative http_status %d", r.HTTPStatus)
	}
	if r.RetryAfterMs != nil && *r.RetryAfterMs < 0 {
		return ErrorRule{}, fmt.Errorf("negative retry_after_ms %d", *r.RetryAfterMs)
	}
	hasBodyRegex := strings.TrimSpace(r.BodyRegex) != ""
	if strings.TrimSpace(r.Provider) == "" && r.HTTPStatus == 0 && strings.TrimSpace(r.ErrorCode) == "" && strings.TrimSpace(r.BodyContains) == "" && !hasBodyRegex {
		return ErrorRule{}, fmt.Errorf("error-rule with error_kind %q must specify at least one match condition", kind)
	}
	if hasBodyRegex {
		re, err := regexp.Compile(r.BodyRegex)
		if err != nil {
			return ErrorRule{}, fmt.Errorf("invalid body_regex %q: %w", r.BodyRegex, err)
		}
		r.compiledRegex = re
	} else {
		r.compiledRegex = nil
	}
	return r, nil
}

// ClassifyError evaluates YAML error-rules first, then built-in Antigravity/Kiro classifiers,
// and extracts retry_after_ms from upstream bodies and rate-limit/retry headers.
func ClassifyError(provider string, status int, errorCode string, body []byte, headers map[string]string, rules []ErrorRule) (string, int64) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	errorCode = strings.TrimSpace(errorCode)
	bodyStr := string(body)

	var kind string
	var retryAfterMs int64

	// Extract signals once so both YAML error-rules and built-in classifiers inspect the same tokens.
	signals := extractErrorSignals(provider, errorCode, body)
	if signals.retryAfterMs > 0 {
		retryAfterMs = signals.retryAfterMs
	}

	for _, rule := range rules {
		if rule.Provider != "" && !strings.EqualFold(strings.TrimSpace(rule.Provider), "*") && !strings.EqualFold(strings.TrimSpace(rule.Provider), provider) {
			continue
		}
		if rule.HTTPStatus > 0 && rule.HTTPStatus != status {
			continue
		}
		if rc := strings.TrimSpace(rule.ErrorCode); rc != "" && !signals.matchesCode(rc) {
			continue
		}
		if sub := strings.TrimSpace(rule.BodyContains); sub != "" && !strings.Contains(strings.ToLower(bodyStr), strings.ToLower(sub)) {
			continue
		}
		if strings.TrimSpace(rule.BodyRegex) != "" {
			re := rule.compiledRegex
			if re == nil {
				var errCompile error
				re, errCompile = regexp.Compile(rule.BodyRegex)
				if errCompile != nil {
					continue
				}
			}
			if !re.MatchString(bodyStr) {
				continue
			}
		}
		kind = strings.TrimSpace(rule.ErrorKind)
		if rule.RetryAfterMs != nil && *rule.RetryAfterMs > 0 {
			retryAfterMs = *rule.RetryAfterMs
		}
		break
	}

	if kind == "" {
		kind = classifyBuiltin(provider, status, signals, bodyStr)
	}

	if retryAfterMs == 0 {
		retryAfterMs = extractHeaderRetryAfterMs(headers)
	}

	return kind, retryAfterMs
}

type errorSignals struct {
	codes         []string
	rpcStatus     string
	detailReasons []string
	kiroType      string
	kiroReason    string
	kiroError     string
	kiroMessage   string
	retryAfterMs  int64
}

func (s errorSignals) matchesCode(target string) bool {
	for _, c := range s.codes {
		if strings.EqualFold(c, target) {
			return true
		}
	}
	return false
}

func (s *errorSignals) addCode(c string) {
	c = strings.TrimSpace(c)
	if c == "" {
		return
	}
	s.codes = append(s.codes, c)
}

func extractErrorSignals(provider, errorCode string, body []byte) errorSignals {
	var sig errorSignals
	sig.addCode(errorCode)

	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || !ojson.ValidBytes(trimmed) {
		return sig
	}

	root := ojson.ParseBytes(trimmed)
	errNode := root.Get("error")
	if !errNode.Exists() && root.IsArray() {
		errNode = root.Get("0.error")
	}

	if errNode.Exists() && errNode.IsObject() {
		sig.addCode(errNode.Get("code").String())
		sig.addCode(errNode.Get("type").String())
		if st := strings.TrimSpace(errNode.Get("status").String()); st != "" {
			sig.rpcStatus = st
			sig.addCode(st)
		}
		sig.addCode(errNode.Get("error").String())
		if msg := strings.TrimSpace(errNode.Get("message").String()); msg != "" {
			sig.kiroMessage = msg
		}
		if details := errNode.Get("details"); details.IsArray() {
			for _, d := range details.Array() {
				if reason := strings.TrimSpace(d.Get("reason").String()); reason != "" {
					sig.detailReasons = append(sig.detailReasons, reason)
					sig.addCode(reason)
				}
				for _, delayStr := range []string{
					d.Get("retryDelay").String(),
					d.Get("metadata.quotaResetDelay").String(),
					d.Get("metadata.retryDelay").String(),
				} {
					if ms := ParseDurationMs(delayStr); ms > 0 && sig.retryAfterMs == 0 {
						sig.retryAfterMs = ms
					}
				}
			}
		}
	}

	if t := strings.TrimSpace(root.Get("__type").String()); t != "" {
		sig.kiroType = t
		sig.addCode(t)
		if idx := strings.LastIndex(t, "#"); idx >= 0 && idx+1 < len(t) {
			sig.addCode(t[idx+1:])
		}
	}
	if r := strings.TrimSpace(root.Get("reason").String()); r != "" {
		sig.kiroReason = r
		sig.addCode(r)
	}
	if e := strings.TrimSpace(root.Get("error").String()); e != "" {
		sig.kiroError = e
		sig.addCode(e)
	}
	if sig.kiroMessage == "" {
		sig.kiroMessage = strings.TrimSpace(firstNonEmptyString(root.Get("message").String(), root.Get("Message").String()))
	}
	sig.addCode(root.Get("code").String())
	sig.addCode(root.Get("status").String())

	_ = provider
	return sig
}

func classifyBuiltin(provider string, status int, sig errorSignals, bodyStr string) string {
	switch provider {
	case "antigravity":
		for _, reason := range sig.detailReasons {
			switch strings.ToUpper(strings.TrimSpace(reason)) {
			case "QUOTA_EXHAUSTED":
				return ErrorKindQuotaExceeded
			case "RATE_LIMIT_EXCEEDED", "MODEL_CAPACITY_EXCEEDED":
				return ErrorKindRateLimited
			case "VALIDATION_REQUIRED", "ACCOUNT_SUSPENDED":
				return ErrorKindAccountSuspended
			}
		}
		switch strings.ToUpper(strings.TrimSpace(sig.rpcStatus)) {
		case "RESOURCE_EXHAUSTED":
			return ErrorKindRateLimited
		case "UNAUTHENTICATED":
			return ErrorKindCredentialExpired
		case "PERMISSION_DENIED":
			return ErrorKindPermissionDenied
		case "NOT_FOUND":
			return ErrorKindModelNotFound
		case "UNAVAILABLE":
			return ErrorKindServerOverloaded
		case "INVALID_ARGUMENT":
			return ErrorKindRequestMalformed
		}
	case "kiro":
		combined := strings.ToUpper(strings.Join(sig.codes, " ") + " " + sig.kiroReason + " " + sig.kiroType + " " + sig.kiroError + " " + sig.kiroMessage + " " + bodyStr)
		switch {
		case strings.Contains(combined, "MONTHLY_REQUEST_COUNT"):
			return ErrorKindQuotaExceeded
		case strings.Contains(combined, "TEMPORARILY_SUSPENDED") ||
			strings.Contains(combined, "ACCOUNT_SUSPENDED") ||
			strings.Contains(bodyStr, "User is not authorized to make this call"):
			return ErrorKindAccountSuspended
		case strings.Contains(combined, "EXPIREDTOKENEXCEPTION"):
			return ErrorKindCredentialExpired
		case strings.Contains(combined, "INVALID_GRANT"):
			return ErrorKindCredentialRevoked
		case strings.Contains(combined, "INVALIDTOKENEXCEPTION") ||
			strings.Contains(bodyStr, "The bearer token included in the request is invalid"):
			return ErrorKindCredentialInvalid
		case strings.Contains(combined, "UNAUTHORIZEDEXCEPTION") || strings.Contains(combined, "UNRECOGNIZEDCLIENTEXCEPTION"):
			return ErrorKindAuthFailed
		case strings.Contains(combined, "ACCESSDENIEDEXCEPTION"):
			return ErrorKindPermissionDenied
		case strings.Contains(combined, "THROTTLINGEXCEPTION") || strings.Contains(combined, "TOOMANYREQUESTSEXCEPTION"):
			return ErrorKindRateLimited
		case strings.Contains(combined, "VALIDATIONEXCEPTION") || strings.Contains(combined, "BADREQUESTEXCEPTION"):
			return ErrorKindRequestMalformed
		case strings.Contains(combined, "CONTENTLENGTHEXCEEDEDEXCEPTION"):
			return ErrorKindContextLengthExceeded
		case strings.Contains(combined, "CONTENTFILTERED"):
			return ErrorKindContentPolicy
		case strings.Contains(combined, "SERVICEUNAVAILABLEEXCEPTION") ||
			strings.Contains(combined, "INTERNALSERVEREXCEPTION") ||
			strings.Contains(combined, "MODELSTREAMERROREXCEPTION"):
			return ErrorKindServerFailed
		}
	}

	// Generic Google/AWS/HTTP fallbacks for any remaining error codes/bodies or HTTP statuses.
	lowerBody := strings.ToLower(bodyStr)
	if strings.Contains(lowerBody, "invalid_grant") {
		return ErrorKindCredentialRevoked
	}
	if strings.Contains(lowerBody, "context length") || strings.Contains(lowerBody, "too many tokens") || strings.Contains(lowerBody, "prompt is too long") {
		return ErrorKindContextLengthExceeded
	}
	switch status {
	case http.StatusUnauthorized:
		return ErrorKindCredentialExpired
	case http.StatusPaymentRequired:
		if provider == "kiro" {
			return ErrorKindQuotaExceeded
		}
		return ErrorKindPaymentRequired
	case http.StatusForbidden:
		return ErrorKindPermissionDenied
	case http.StatusNotFound:
		return ErrorKindModelNotFound
	case http.StatusTooManyRequests:
		return ErrorKindRateLimited
	case http.StatusServiceUnavailable, 529:
		return ErrorKindServerOverloaded
	case http.StatusBadRequest:
		return ErrorKindRequestMalformed
	}
	if status >= 500 {
		return ErrorKindServerFailed
	}
	return ""
}

// ParseDurationMs parses Go/Google RPC duration strings (e.g. "32s", "1m30s", "1500ms") into positive milliseconds.
func ParseDurationMs(raw string) int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0
	}
	ms := d.Milliseconds()
	if ms <= 0 {
		return 1
	}
	return ms
}

func extractHeaderRetryAfterMs(headers map[string]string) int64 {
	if len(headers) == 0 {
		return 0
	}
	if rawMs := strings.TrimSpace(headers["retry-after-ms"]); rawMs != "" {
		if ms, err := strconv.ParseInt(rawMs, 10, 64); err == nil && ms > 0 {
			return ms
		}
		if f, err := strconv.ParseFloat(rawMs, 64); err == nil && f > 0 {
			return int64(f)
		}
	}
	if raw := strings.TrimSpace(headers["retry-after"]); raw != "" {
		if sec, err := strconv.ParseFloat(raw, 64); err == nil && sec > 0 {
			return int64(sec * 1000)
		}
		if d := ParseDurationMs(raw); d > 0 {
			return d
		}
		if t, err := http.ParseTime(raw); err == nil {
			if delta := time.Until(t); delta > 0 {
				return delta.Milliseconds()
			}
		}
	}
	return 0
}
