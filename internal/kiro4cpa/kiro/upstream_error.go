package kiro

import (
	"errors"
	"fmt"
	"strings"
)

type ErrorKind int

const (
	ErrUnknown        ErrorKind = iota
	ErrTokenInvalid             // force one refresh and retry, then 401
	ErrQuotaExhausted           // 402; CPA cools the credential down and fails over
	ErrForbidden                // 403 (suspended, unsubscribed, ...); CPA fails over
	ErrRateLimited              // 429; CPA applies its own backoff
	ErrBadRequest               // 400; the request itself is wrong, no failover
	ErrRetryable                // transient upstream failure, reported as 502
)

type UpstreamError struct {
	Status                   int
	Kind                     ErrorKind
	Body                     string
	ThinkingSignatureInvalid bool
}

func (e *UpstreamError) Error() string {
	return fmt.Sprintf("kiro upstream HTTP %d: %s", e.Status, e.Body)
}

// classifyUpstream follows kiro.rs provider.rs error handling.
func classifyUpstream(status int, body []byte) *UpstreamError {
	text := string(body)
	return &UpstreamError{Status: status, Kind: kindOf(status, text), Body: text,
		ThinkingSignatureInvalid: status == 400 && isThinkingSignatureInvalid(body)}
}

func kindOf(status int, body string) ErrorKind {
	switch {
	case status == 401:
		return ErrTokenInvalid
	case status == 403 && strings.Contains(body, "The bearer token included in the request is invalid"):
		return ErrTokenInvalid
	case status == 403:
		// Any other 403 is about the account, not the request; a 400 here would
		// stop CPA from rotating to another credential.
		return ErrForbidden
	case status == 402:
		return ErrQuotaExhausted
	case status == 429:
		return ErrRateLimited
	case status == 408 || status == 524 || status >= 500:
		return ErrRetryable
	case status >= 400:
		return ErrBadRequest
	default:
		return ErrUnknown
	}
}

// Kiro answers an account it has suspended with this 403 on every call, while
// its refresh token still works; nothing else tells the panel about it.
const blockedAccountMessage = "User is not authorized to make this call"

func isAccountBlocked(err error) bool {
	var up *UpstreamError
	return errors.As(err, &up) && up.Status == 403 && up.Kind == ErrForbidden &&
		strings.Contains(up.Body, blockedAccountMessage)
}
