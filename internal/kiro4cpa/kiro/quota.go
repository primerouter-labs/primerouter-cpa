package kiro

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/kiro4cpa/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kiro4cpa/hostapi"
)

// UsageLimitsResponse captures raw and parsed getUsageLimits output.
type UsageLimitsResponse struct {
	NextDateReset    float64 `json:"nextDateReset"`
	SubscriptionInfo *struct {
		SubscriptionTitle string `json:"subscriptionTitle"`
	} `json:"subscriptionInfo"`
	UserInfo *struct {
		Email  string `json:"email"`
		UserID string `json:"userId"`
	} `json:"userInfo"`
	UsageBreakdownList []usageItem    `json:"usageBreakdownList"`
	Raw                map[string]any `json:"-"`
}

type usageItem struct {
	ResourceType  string        `json:"resourceType"`
	DisplayName   string        `json:"displayName"`
	Used          *float64      `json:"currentUsageWithPrecision"`
	UsedCoarse    float64       `json:"currentUsage"`
	Limit         *float64      `json:"usageLimitWithPrecision"`
	LimitCoarse   float64       `json:"usageLimit"`
	NextDateReset float64       `json:"nextDateReset"`
	FreeTrialInfo *usageAllowed `json:"freeTrialInfo"`
	Bonuses       []usageBonus  `json:"bonuses"`
}

type usageAllowed struct {
	Used        *float64 `json:"currentUsageWithPrecision"`
	UsedCoarse  float64  `json:"currentUsage"`
	Limit       *float64 `json:"usageLimitWithPrecision"`
	LimitCoarse float64  `json:"usageLimit"`
	Expiry      float64  `json:"freeTrialExpiry"`
	Status      string   `json:"freeTrialStatus"`
}

type usageBonus struct {
	DisplayName string   `json:"displayName"`
	UsedPrecise *float64 `json:"currentUsageWithPrecision"`
	Used        float64  `json:"currentUsage"`
	LimitPrec   *float64 `json:"usageLimitWithPrecision"`
	Limit       float64  `json:"usageLimit"`
	ExpiresAt   float64  `json:"expiresAt"`
	Status      string   `json:"status"`
}

func preferredQuotaValue(precise *float64, coarse float64) float64 {
	if precise != nil {
		return *precise
	}
	return coarse
}

const quotaActive = "ACTIVE"

// FetchUsageLimits queries Kiro getUsageLimits (with isEmailRequired=true) synchronously.
func FetchUsageLimits(ctx context.Context, cred Credential, cfg config.PluginConfig) (*UsageLimitsResponse, *hostapi.HTTPResponse, error) {
	version := usageAPIClientVersion
	regions := restRegionCandidates(cred)

	type attempt struct {
		region     string
		profileArn string
	}
	var attempts []attempt
	for _, reg := range regions {
		if arn := effectiveProfileARN(cred); arn != "" {
			attempts = append(attempts, attempt{region: reg, profileArn: arn})
		}
		attempts = append(attempts, attempt{region: reg, profileArn: ""})
	}

	var lastResp *hostapi.HTTPResponse
	var lastErr error
	for idx, att := range attempts {
		resp, err := sendUsageRequest(ctx, cred, cfg, &version, hostapi.HTTPRequest{
			Method: http.MethodGet,
			URL:    usageLimitsURLWith(cred, cfg, att.region, att.profileArn),
		})
		if resp != nil {
			lastResp = resp
		}
		if err == nil && unsupportedManagementVersion(resp.StatusCode, resp.Body) {
			return nil, resp, managementVersionError(version)
		}
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode == http.StatusOK {
			var parsed UsageLimitsResponse
			if errDec := json.Unmarshal(resp.Body, &parsed); errDec != nil {
				return nil, resp, fmt.Errorf("decode kiro usage limits: %w", errDec)
			}
			var rawMap map[string]any
			_ = json.Unmarshal(resp.Body, &rawMap)
			parsed.Raw = rawMap
			return &parsed, resp, nil
		}

		if up := classifyUpstream(resp.StatusCode, resp.Body); up.Kind == ErrTokenInvalid {
			return nil, resp, up
		}
		bodyStr := string(resp.Body)
		shouldRetry := resp.StatusCode == http.StatusForbidden ||
			(resp.StatusCode == http.StatusBadRequest &&
				(strings.Contains(bodyStr, "Invalid profileArn") || strings.Contains(bodyStr, "Improperly formed request")))
		if isAccountBlocked(&UpstreamError{Status: resp.StatusCode, Kind: ErrForbidden, Body: bodyStr}) {
			return nil, resp, classifyUpstream(resp.StatusCode, resp.Body)
		}
		if shouldRetry && idx+1 < len(attempts) {
			continue
		}
		return nil, resp, classifyUpstream(resp.StatusCode, resp.Body)
	}

	if lastResp != nil {
		return nil, lastResp, classifyUpstream(lastResp.StatusCode, lastResp.Body)
	}
	if lastErr != nil {
		return nil, nil, lastErr
	}
	return nil, nil, errors.New("no available quota endpoint")
}

// A version rejection is independent of profile and region. Retry this URL
// once and use the effective version for any later regional fallback.
func sendUsageRequest(ctx context.Context, c Credential, cfg config.PluginConfig, version *string, req hostapi.HTTPRequest) (*hostapi.HTTPResponse, error) {
	for {
		req.Headers = managementHeaders(c, cfg, *version)
		resp, err := hostapi.HTTPDoWithContext(ctx, req)
		if err != nil || *version == cfg.ClientVersion || !unsupportedManagementVersion(resp.StatusCode, resp.Body) {
			return resp, err
		}
		*version = cfg.ClientVersion
	}
}

func usageLimitsURL(c Credential, cfg config.PluginConfig) string {
	return usageLimitsURLWith(c, cfg, c.restRegion(), effectiveProfileARN(c))
}

func usageLimitsURLWith(c Credential, cfg config.PluginConfig, region, profileArn string) string {
	q := url.Values{
		"origin":          {"AI_EDITOR"},
		"resourceType":    {"AGENTIC_REQUEST"},
		"isEmailRequired": {"true"},
	}
	if profileArn != "" {
		q.Set("profileArn", profileArn)
	}
	if region == "" {
		region = c.restRegion()
	}
	return "https://" + apiHost(cfg, region, true) + "/getUsageLimits?" + q.Encode()
}
