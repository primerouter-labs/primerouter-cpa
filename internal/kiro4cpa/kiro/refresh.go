package kiro

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/kiro4cpa/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kiro4cpa/hostapi"
)

// ErrInvalidGrant means the refresh token is permanently revoked.
var ErrInvalidGrant = errors.New("kiro refresh token rejected (invalid_grant)")

// Observed Kiro access tokens live 3600s; used when upstream omits expiresIn.
const defaultTokenLifetime = time.Hour

// refreshCredential refreshes c using context-aware HTTP transport.
func refreshCredential(c Credential, cfg config.PluginConfig, _ string, now time.Time) (Credential, error) {
	updated, _, err := RefreshCredentialCtx(context.Background(), c, cfg, now)
	return updated, err
}

// RefreshCredentialCtx explicitly refreshes a Kiro OAuth/IdC/ExternalIDP credential.
func RefreshCredentialCtx(ctx context.Context, c Credential, cfg config.PluginConfig, now time.Time) (Credential, *hostapi.HTTPResponse, error) {
	if c.AuthMethod == AuthMethodAPIKey {
		return c, nil, errors.New("kiro api_key credential does not support refresh")
	}
	if strings.TrimSpace(c.RefreshToken) == "" {
		return c, nil, errors.New("kiro credential missing refreshToken")
	}
	req, err := buildRefreshRequest(c, cfg)
	if err != nil {
		return c, nil, err
	}
	resp, err := hostapi.HTTPDoWithContext(ctx, req)
	if err != nil {
		return c, nil, fmt.Errorf("kiro refresh: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return c, resp, refreshFailure(resp.StatusCode, resp.Body)
	}
	updated, err := applyRefresh(c, resp.Body, now)
	return updated, resp, err
}

func buildRefreshRequest(c Credential, cfg config.PluginConfig) (hostapi.HTTPRequest, error) {
	if err := validateRegion(c.AuthRegion); err != nil {
		return hostapi.HTTPRequest{}, err
	}
	switch c.AuthMethod {
	case AuthMethodIDC:
		if strings.TrimSpace(c.ClientID) == "" || strings.TrimSpace(c.ClientSecret) == "" {
			return hostapi.HTTPRequest{}, errors.New("kiro idc credential requires clientId and clientSecret")
		}
		body, _ := json.Marshal(map[string]string{
			"clientId": c.ClientID, "clientSecret": c.ClientSecret,
			"refreshToken": c.RefreshToken, "grantType": "refresh_token",
		})
		return hostapi.HTTPRequest{
			Method: http.MethodPost,
			URL:    fmt.Sprintf("https://oidc.%s.amazonaws.com/token", c.AuthRegion),
			Headers: map[string][]string{
				"Content-Type":          {"application/json"},
				"user-agent":            {fmt.Sprintf("aws-sdk-js/3.980.0 ua/2.1 os/%s lang/js md/nodejs#%s api/sso-oidc#3.980.0 m/E KiroIDE", cfg.OSVersion, cfg.NodeVersion)},
				"x-amz-user-agent":      {"aws-sdk-js/3.980.0 KiroIDE"},
				"amz-sdk-invocation-id": {newUUID()},
				"amz-sdk-request":       {"attempt=1; max=4"},
			},
			Body: body,
		}, nil
	case AuthMethodExternalIDP:
		if strings.TrimSpace(c.ClientID) == "" || strings.TrimSpace(c.TokenEndpoint) == "" {
			return hostapi.HTTPRequest{}, errors.New("kiro external_idp credential requires clientId and tokenEndpoint")
		}
		form := url.Values{
			"client_id":     {c.ClientID},
			"grant_type":    {"refresh_token"},
			"refresh_token": {c.RefreshToken},
		}
		if c.Scopes != "" {
			form.Set("scope", c.Scopes)
		}
		return hostapi.HTTPRequest{
			Method: http.MethodPost,
			URL:    c.TokenEndpoint,
			Headers: map[string][]string{
				"Content-Type": {"application/x-www-form-urlencoded"},
				"Accept":       {"application/json"},
			},
			Body: []byte(form.Encode()),
		}, nil
	default:
		body, _ := json.Marshal(map[string]string{"refreshToken": c.RefreshToken})
		return hostapi.HTTPRequest{
			Method: http.MethodPost,
			URL:    fmt.Sprintf("https://prod.%s.auth.desktop.kiro.dev/refreshToken", c.AuthRegion),
			Headers: map[string][]string{
				"Accept":       {"application/json, text/plain, */*"},
				"Content-Type": {"application/json"},
				"User-Agent":   {fmt.Sprintf("KiroIDE-%s-%s", cfg.ClientVersion, machineID(c))},
			},
			Body: body,
		}, nil
	}
}

type kiroRefreshResponse struct {
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
	ProfileArn   string `json:"profileArn"`
	ExpiresIn    int64  `json:"expiresIn"`
}

type oauthTokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
}

func applyRefresh(c Credential, body []byte, now time.Time) (Credential, error) {
	var r kiroRefreshResponse
	if c.AuthMethod == AuthMethodExternalIDP {
		var o oauthTokenResponse
		if err := json.Unmarshal(body, &o); err != nil {
			return c, fmt.Errorf("decode kiro refresh response: %w", err)
		}
		r = kiroRefreshResponse{AccessToken: o.AccessToken, RefreshToken: o.RefreshToken, ExpiresIn: o.ExpiresIn}
	} else if err := json.Unmarshal(body, &r); err != nil {
		return c, fmt.Errorf("decode kiro refresh response: %w", err)
	}
	if r.AccessToken == "" {
		return c, errors.New("kiro refresh response has no accessToken")
	}
	c.AccessToken = r.AccessToken
	if r.RefreshToken != "" {
		c.RefreshToken = r.RefreshToken
	}
	if r.ProfileArn != "" && (effectiveProfileARN(c) == "" || !enterpriseAccount(c)) {
		c.ProfileArn = r.ProfileArn
	}
	lifetime := defaultTokenLifetime
	if r.ExpiresIn > 0 {
		lifetime = time.Duration(r.ExpiresIn) * time.Second
	}
	c.ExpiresAt = now.Add(lifetime).UTC().Format(time.RFC3339)
	return c, nil
}

func refreshFailure(status int, body []byte) error {
	// A description mentioning invalid_grant is not a permanent rejection.
	// Accept the OAuth code, the AWS IdC exception, and the plain-text reply.
	if status == http.StatusBadRequest {
		var problem struct {
			Code string `json:"error"`
			Type string `json:"__type"`
		}
		if strings.TrimSpace(string(body)) == "invalid_grant" ||
			json.Unmarshal(body, &problem) == nil && (problem.Code == "invalid_grant" ||
				problem.Code == "" && problem.Type == "InvalidGrantException") {
			return ErrInvalidGrant
		}
	}
	return classifyUpstream(status, body)
}
