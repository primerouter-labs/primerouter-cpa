package sidecar

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/facts"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/httptransport"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// ExecutorWrapper wraps a ProviderExecutor to record raw upstream timing/facts,
// block implicit background/401 refreshes, and enforce single-attempt execution.
type ExecutorWrapper struct {
	inner coreauth.ProviderExecutor
}

// WrapExecutor wraps inner with sidecar facts observation.
func WrapExecutor(inner coreauth.ProviderExecutor) *ExecutorWrapper {
	return &ExecutorWrapper{inner: inner}
}

// Unwrap returns the wrapped executor for coreauth.ExecutorUnwrapper.
func (w *ExecutorWrapper) Unwrap() coreauth.ProviderExecutor {
	return w.inner
}

func (w *ExecutorWrapper) Identifier() string {
	return w.inner.Identifier()
}

// RequestToFormat forwards optional requestToFormatResolver behavior.
func (w *ExecutorWrapper) RequestToFormat(req cliproxyexecutor.Request, opts cliproxyexecutor.Options) sdktranslator.Format {
	type formatResolver interface {
		RequestToFormat(cliproxyexecutor.Request, cliproxyexecutor.Options) sdktranslator.Format
	}
	if r, ok := w.inner.(formatResolver); ok && r != nil {
		return r.RequestToFormat(req, opts)
	}
	return ""
}

func (w *ExecutorWrapper) Refresh(ctx context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, &coreauth.Error{
		Code:       "implicit_refresh_disabled",
		Message:    "implicit refresh is disabled on data plane",
		HTTPStatus: http.StatusUnauthorized,
	}
}

func (w *ExecutorWrapper) CountTokens(ctx context.Context, auth *coreauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return w.inner.CountTokens(ctx, auth, req, opts)
}

func (w *ExecutorWrapper) HttpRequest(ctx context.Context, auth *coreauth.Auth, req *http.Request) (*http.Response, error) {
	return w.inner.HttpRequest(ctx, auth, req)
}

func (w *ExecutorWrapper) Execute(ctx context.Context, auth *coreauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	rec := facts.RecorderFromContext(ctx)
	resp, err := w.inner.Execute(ctx, auth, req, opts)
	if err != nil && rec != nil {
		captureStatusError(rec, err)
	}
	return resp, err
}

func (w *ExecutorWrapper) ExecuteStream(ctx context.Context, auth *coreauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	rec := facts.RecorderFromContext(ctx)
	res, err := w.inner.ExecuteStream(ctx, auth, req, opts)
	if err != nil {
		if rec != nil {
			captureStatusError(rec, err)
		}
		return nil, err
	}
	return res, nil
}

func captureStatusError(rec *facts.Recorder, err error) {
	if rec == nil || err == nil {
		return
	}
	var statusCoder interface{ StatusCode() int }
	if errors.As(err, &statusCoder) && statusCoder != nil {
		code := statusCoder.StatusCode()
		if code >= 400 {
			rec.RecordFallbackUpstreamError(code, "", err.Error())
		}
	}
}

// FactsRoundTripperDecorator returns an httptransport.Decorator that observes
// raw upstream HTTP status, headers, TTFB, and error bodies.
func FactsRoundTripperDecorator(rec *facts.Recorder) httptransport.Decorator {
	return func(next http.RoundTripper) http.RoundTripper {
		return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			start := time.Now()
			inference := rec != nil && facts.IsInferenceRequest(req.Context())
			if inference {
				rec.RecordInferenceHTTP(req, nil)
			}
			resp, err := next.RoundTrip(req)
			if inference && resp != nil {
				rec.RecordInferenceHTTP(req, resp)
			}
			if err != nil {
				if rec != nil {
					if errors.Is(err, context.Canceled) {
						rec.RecordTerminalError("cancelled", "", err.Error())
					} else {
						rec.RecordTerminalError("transport_error", "", err.Error())
					}
				}
				return nil, err
			}
			if rec != nil {
				rec.RecordUpstreamMeta(resp.StatusCode, resp.Header, time.Since(start))
				if resp.Body != nil {
					resp.Body = &observingBody{
						inner:      resp.Body,
						rec:        rec,
						start:      start,
						statusCode: resp.StatusCode,
					}
				}
			}
			return resp, nil
		})
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type observingBody struct {
	inner      io.ReadCloser
	rec        *facts.Recorder
	start      time.Time
	statusCode int
	firstByte  bool
	errBuf     bytes.Buffer
	closed     bool
}

func (b *observingBody) Read(p []byte) (int, error) {
	n, err := b.inner.Read(p)
	if n > 0 {
		if !b.firstByte {
			b.firstByte = true
			b.rec.UpdateTTFB(time.Since(b.start))
		}
		chunk := p[:n]
		if b.statusCode >= 400 {
			b.errBuf.Write(chunk)
		}
	}
	if err != nil {
		b.finalizeBody()
	}
	return n, err
}

func (b *observingBody) Close() error {
	b.finalizeBody()
	return b.inner.Close()
}

func (b *observingBody) finalizeBody() {
	if b.closed {
		return
	}
	b.closed = true
	if b.statusCode >= 400 {
		bodyStr := b.errBuf.String()
		b.rec.RecordUpstreamError(b.statusCode, facts.ExtractErrorCode(b.errBuf.Bytes()), bodyStr)
		b.rec.RecordTerminalError("upstream_error", facts.ExtractErrorCode(b.errBuf.Bytes()), bodyStr)
	}
}
