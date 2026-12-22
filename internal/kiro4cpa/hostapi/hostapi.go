package hostapi

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/httptransport"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
)

type httpClientContextKey struct{}

// WithHTTPClient attaches a proxy-configured HTTP client to ctx.
func WithHTTPClient(ctx context.Context, client *http.Client) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if client == nil {
		return ctx
	}
	return context.WithValue(ctx, httpClientContextKey{}, client)
}

// BuildHTTPClient builds a pure-Go HTTP client configured for proxyURL.
func BuildHTTPClient(proxyURL string, timeout time.Duration) (*http.Client, error) {
	proxyStr := strings.TrimSpace(proxyURL)
	if proxyStr == "" {
		return &http.Client{Timeout: timeout}, nil
	}
	transport, _, err := proxyutil.BuildHTTPTransport(proxyStr)
	if err != nil {
		return nil, fmt.Errorf("build kiro proxy transport: %w", err)
	}
	if transport == nil {
		return &http.Client{Timeout: timeout}, nil
	}
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
	}, nil
}

// ClientFromContext returns the decorated HTTP client from ctx or a default client.
func ClientFromContext(ctx context.Context) *http.Client {
	var client *http.Client
	if ctx != nil {
		client, _ = ctx.Value(httpClientContextKey{}).(*http.Client)
	}
	if client == nil {
		client = &http.Client{}
	}
	return httptransport.Decorate(ctx, client)
}

// HTTPRequest represents an outbound upstream HTTP request.
type HTTPRequest struct {
	HostCallbackID string              `json:"host_callback_id,omitempty"`
	Method         string              `json:"method,omitempty"`
	URL            string              `json:"url,omitempty"`
	Headers        map[string][]string `json:"headers,omitempty"`
	Body           []byte              `json:"body,omitempty"`
}

// HTTPResponse represents a buffered upstream HTTP response.
type HTTPResponse struct {
	StatusCode int                 `json:"StatusCode"`
	Headers    map[string][]string `json:"Headers"`
	Body       []byte              `json:"Body"`
}

// HTTPDo executes req using context.Background().
func HTTPDo(req HTTPRequest) (*HTTPResponse, error) {
	return HTTPDoWithContext(context.Background(), req)
}

// HTTPDoWithContext executes req using the context's HTTP client and cancellation.
func HTTPDoWithContext(ctx context.Context, req HTTPRequest) (*HTTPResponse, error) {
	resp, err := HTTPDoStreamWithContext(ctx, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, errRead := io.ReadAll(resp.Body)
	if errRead != nil {
		return nil, errRead
	}
	return &HTTPResponse{
		StatusCode: resp.StatusCode,
		Headers:    resp.Header.Clone(),
		Body:       body,
	}, nil
}

// HTTPDoStreamWithContext executes req and returns the open *http.Response stream.
func HTTPDoStreamWithContext(ctx context.Context, req HTTPRequest) (*http.Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var bodyReader io.Reader
	if len(req.Body) > 0 {
		bodyReader = bytes.NewReader(req.Body)
	}
	httpReq, err := http.NewRequestWithContext(ctx, req.Method, req.URL, bodyReader)
	if err != nil {
		return nil, err
	}
	for k, vals := range req.Headers {
		for _, v := range vals {
			httpReq.Header.Add(k, v)
		}
	}
	client := ClientFromContext(ctx)
	return client.Do(httpReq)
}
