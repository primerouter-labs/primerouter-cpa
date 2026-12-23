package kiro

import (
	"crypto/rand"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/kiro4cpa/config"
)

// Regions are spliced into credential-bearing hostnames, so anything outside
// the AWS region shape is rejected to keep tokens on AWS/Kiro hosts.
var regionPattern = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]$`)

const (
	socialPlaceholderARN    = "arn:aws:codewhisperer:us-east-1:699475941385:profile/EHGA3GRVQMUK"
	builderIDPlaceholderARN = "arn:aws:codewhisperer:us-east-1:638616132270:profile/AAAACCCCXXXX"
	usageAPIClientVersion   = "0.9.2"
)

func effectiveProfileARN(c Credential) string {
	if c.ProfileArn == builderIDPlaceholderARN {
		return ""
	}
	return c.ProfileArn
}

// managementProfileARN returns the profileArn query parameter required by
// management.{region}.kiro.dev endpoints (getUsageLimits, ListAvailableModels).
// API key accounts omit profileArn; enterprise accounts only use their real ARN;
// Builder ID and Social accounts use their shared placeholder ARN when unset.
func managementProfileARN(c Credential) string {
	switch {
	case c.AuthMethod == AuthMethodAPIKey:
		return ""
	case enterpriseAccount(c):
		return effectiveProfileARN(c)
	case effectiveProfileARN(c) != "":
		return effectiveProfileARN(c)
	case c.AuthMethod == AuthMethodSocial:
		return socialPlaceholderARN
	default:
		return builderIDPlaceholderARN
	}
}

func restRegionCandidates(c Credential) []string {
	primary := c.restRegion()
	if primary == "eu-central-1" {
		return []string{"eu-central-1", "us-east-1"}
	}
	return []string{"us-east-1", "eu-central-1"}
}

type managementTarget struct {
	region, profileArn string
}

// A selected enterprise profile defines the entitlement. Never replace it
// with an unscoped request or use the OIDC login region for that profile.
func managementTargets(c Credential) ([]managementTarget, error) {
	if enterpriseAccount(c) && effectiveProfileARN(c) != "" {
		if !validEnterpriseARN(c.ProfileArn) {
			return nil, errProfileRejected
		}
		return []managementTarget{{regionFromARN(c.ProfileArn), c.ProfileArn}}, nil
	}
	var targets []managementTarget
	defaultARN := managementProfileARN(c)
	for _, region := range restRegionCandidates(c) {
		if defaultARN != "" {
			targets = append(targets, managementTarget{region, defaultARN})
		}
		if c.AuthMethod == AuthMethodAPIKey || enterpriseAccount(c) {
			targets = append(targets, managementTarget{region, ""})
		} else if c.AuthMethod == AuthMethodSocial && defaultARN != socialPlaceholderARN {
			targets = append(targets, managementTarget{region, socialPlaceholderARN})
		} else if c.AuthMethod != AuthMethodSocial && defaultARN != builderIDPlaceholderARN {
			targets = append(targets, managementTarget{region, builderIDPlaceholderARN})
		}
	}
	return targets, nil
}

func profileRejected(c Credential, up *UpstreamError) bool {
	return enterpriseAccount(c) && effectiveProfileARN(c) != "" &&
		(up.Kind == ErrBadRequest || up.Kind == ErrForbidden) &&
		strings.Contains(up.Body, "Invalid profileArn")
}

func validateRegion(region string) error {
	if !regionPattern.MatchString(region) {
		return fmt.Errorf("invalid kiro region %q", region)
	}
	return nil
}

// streamingProfileARN is the profileArn injected into generateAssistantResponse.
func streamingProfileARN(c Credential) string {
	switch {
	case c.AuthMethod == AuthMethodAPIKey:
		return ""
	case c.ProfileArn != "":
		return c.ProfileArn
	case c.AuthMethod == AuthMethodSocial:
		return socialPlaceholderARN
	default:
		return builderIDPlaceholderARN
	}
}

func generateURL(c Credential, cfg config.PluginConfig) (string, error) {
	region := c.apiRegion(cfg.DefaultRegion)
	if err := validateRegion(region); err != nil {
		return "", err
	}
	return "https://" + apiHost(cfg, region, false) + "/generateAssistantResponse", nil
}

// Management uses a separate host on kiro.dev. Never mix domain families on retry.
func apiHost(cfg config.PluginConfig, region string, management bool) string {
	if cfg.EffectiveAPIDomain() == "amazonaws" {
		return fmt.Sprintf("q.%s.amazonaws.com", region)
	}
	if management {
		return fmt.Sprintf("management.%s.kiro.dev", region)
	}
	return fmt.Sprintf("runtime.%s.kiro.dev", region)
}

func listModelsURL(c Credential, cfg config.PluginConfig, nextToken string) string {
	return listModelsURLWith(c, cfg, c.restRegion(), managementProfileARN(c), nextToken)
}

func listModelsURLWith(c Credential, cfg config.PluginConfig, region, profileArn, nextToken string) string {
	q := url.Values{"origin": {"AI_EDITOR"}}
	if profileArn != "" {
		q.Set("profileArn", profileArn)
	}
	if nextToken != "" {
		q.Set("nextToken", nextToken)
	}
	if region == "" {
		region = c.restRegion()
	}
	return "https://" + apiHost(cfg, region, true) + "/ListAvailableModels?" + q.Encode()
}

func streamHeaders(c Credential, cfg config.PluginConfig) map[string][]string {
	mid := machineID(c)
	h := map[string][]string{
		"Content-Type":                {"application/json"},
		"x-amzn-codewhisperer-optout": {"true"},
		"x-amzn-kiro-agent-mode":      {"vibe"},
		"x-amz-user-agent":            {fmt.Sprintf("aws-sdk-js/1.0.34 KiroIDE-%s-%s", cfg.ClientVersion, mid)},
		"user-agent": {fmt.Sprintf("aws-sdk-js/1.0.34 ua/2.1 os/%s lang/js md/nodejs#%s api/codewhispererstreaming#1.0.34 m/E KiroIDE-%s-%s",
			cfg.OSVersion, cfg.NodeVersion, cfg.ClientVersion, mid)},
		"amz-sdk-invocation-id": {newUUID()},
		"amz-sdk-request":       {"attempt=1; max=3"},
		"Authorization":         {"Bearer " + c.bearerToken()},
	}
	if t := tokenType(c); t != "" {
		h["tokentype"] = []string{t}
	}
	return h
}

func unsupportedManagementVersion(status int, body []byte) bool {
	return status == 403 && (strings.Contains(string(body), "FEATURE_NOT_SUPPORTED") ||
		strings.Contains(string(body), "This version of Kiro is no longer supported"))
}

func managementVersionError(version string) *UpstreamError {
	return &UpstreamError{Status: 403, Kind: ErrForbidden, Body: fmt.Sprintf("Kiro IDE version %s is no longer supported (FEATURE_NOT_SUPPORTED)", version)}
}

func managementHeaders(c Credential, cfg config.PluginConfig, version string) map[string][]string {
	mid := machineID(c)
	h := map[string][]string{
		"Authorization":    {"Bearer " + c.bearerToken()},
		"x-amz-user-agent": {fmt.Sprintf("aws-sdk-js/1.0.0 KiroIDE-%s-%s", version, mid)},
		"user-agent": {fmt.Sprintf("aws-sdk-js/1.0.0 ua/2.1 os/%s lang/js md/nodejs#%s api/codewhispererruntime#1.0.0 m/N,E KiroIDE-%s-%s",
			cfg.OSVersion, cfg.NodeVersion, version, mid)},
	}
	if t := tokenType(c); t != "" {
		h["tokentype"] = []string{t}
	}
	return h
}

// tokenType is required by upstream for non-OAuth bearer kinds; without it
// the request is rejected silently.
func tokenType(c Credential) string {
	switch c.AuthMethod {
	case AuthMethodAPIKey:
		return "API_KEY"
	case AuthMethodExternalIDP:
		return "EXTERNAL_IDP"
	default:
		return ""
	}
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
