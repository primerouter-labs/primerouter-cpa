package kiro

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/kiro4cpa/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kiro4cpa/hostapi"
)

const (
	ProviderBuilderID  = "BuilderId"
	ProviderEnterprise = "Enterprise"
)

var enterpriseARN = regexp.MustCompile(`^arn:aws:codewhisperer:(us-east-1|eu-central-1):[0-9]{12}:profile/[A-Za-z0-9_.-]+$`)

func validEnterpriseARN(arn string) bool {
	return arn != builderIDPlaceholderARN && arn != socialPlaceholderARN && enterpriseARN.MatchString(arn)
}

func isEnterpriseStartURL(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" || host == "view.awsapps.com" {
		return false
	}
	return strings.HasSuffix(host, ".awsapps.com") || host != ""
}

func providerFor(c Credential) string {
	if p := strings.TrimSpace(c.Provider); p != "" {
		return p
	}
	if c.AuthMethod == AuthMethodIDC {
		if isEnterpriseStartURL(c.StartURL) {
			return ProviderEnterprise
		}
		return ProviderBuilderID
	}
	return ""
}

func enterpriseAccount(c Credential) bool {
	return c.AuthMethod == AuthMethodExternalIDP ||
		(c.AuthMethod == AuthMethodIDC &&
			(strings.EqualFold(providerFor(c), ProviderEnterprise) || isEnterpriseStartURL(c.StartURL)))
}

// resolveEnterpriseProfileCtx discovers a unique enterprise profile ARN across regions
// when an enterprise credential does not already carry one.
func resolveEnterpriseProfileCtx(ctx context.Context, c Credential, cfg config.PluginConfig) (Credential, error) {
	if effectiveProfileARN(c) != "" || !enterpriseAccount(c) {
		return c, nil
	}
	return discoverProfileCtx(ctx, c, cfg)
}

// discoverProfileCtx queries ListAvailableProfiles across Kiro management regions
// and attaches the unique valid enterprise profile ARN to c.
func discoverProfileCtx(ctx context.Context, c Credential, cfg config.PluginConfig) (Credential, error) {
	if effectiveProfileARN(c) != "" {
		return c, nil
	}
	if strings.TrimSpace(c.AccessToken) == "" {
		return c, errors.New("Kiro profile discovery requires a valid access token")
	}
	var selected string
	var lastRegionErr error
	succeededRegions := 0
	for _, region := range restRegionCandidates(c) {
		endpoint := profileEndpoint{region: region}
		next := ""
		seen := map[string]bool{}
		regionFailed := false
		for page := 0; ; page++ {
			if page >= 10 {
				return c, errors.New("Kiro profile discovery exceeded 10 pages")
			}
			result, err := endpoint.fetchPage(ctx, c, cfg, next)
			if err != nil {
				lastRegionErr = err
				regionFailed = true
				break
			}
			for _, profile := range result.Profiles {
				arn := strings.TrimSpace(profile.ARN)
				if !validEnterpriseARN(arn) || regionFromARN(arn) != region {
					return c, errors.New("Kiro returned an invalid profile ARN")
				}
				if selected != "" && selected != arn {
					return c, errors.New("Multiple Kiro profiles found. Import the enterprise credential with a profile ARN")
				}
				selected = arn
			}
			next = result.NextToken
			if next == "" {
				break
			}
			if seen[next] {
				return c, errors.New("Kiro profile discovery returned a repeated page token")
			}
			seen[next] = true
		}
		if !regionFailed {
			succeededRegions++
		}
	}
	if selected == "" {
		if succeededRegions == 0 && lastRegionErr != nil {
			return c, lastRegionErr
		}
		return c, errors.New("No Kiro profile found. Check the subscription and IAM Identity Center assignment")
	}
	c.ProfileArn = selected
	return c, nil
}

type profilePage struct {
	Profiles []struct {
		ARN string `json:"arn"`
	} `json:"profiles"`
	NextToken string `json:"nextToken"`
}

// Some management hosts expose ListAvailableProfiles only via AWS JSON.
// Keep the selected protocol for the remaining pages of this region.
type profileEndpoint struct {
	region  string
	awsJSON bool
}

func (ep *profileEndpoint) fetchPage(ctx context.Context, c Credential, cfg config.PluginConfig, next string) (profilePage, error) {
	var page profilePage
	payload := struct {
		NextToken  string `json:"nextToken,omitempty"`
		MaxResults int    `json:"maxResults,omitempty"`
	}{NextToken: next}
	headers := managementHeaders(c, cfg, cfg.ClientVersion)
	headers["Content-Type"] = []string{"application/json"}
	path := "/listAvailableProfiles"
	if ep.awsJSON {
		path = "/"
		payload.MaxResults = 10
		headers["Content-Type"] = []string{"application/x-amz-json-1.0"}
		headers["x-amz-target"] = []string{"AmazonCodeWhispererService.ListAvailableProfiles"}
	}
	body, _ := json.Marshal(payload)
	req := hostapi.HTTPRequest{
		Method:  http.MethodPost,
		URL:     "https://" + apiHost(cfg, ep.region, true) + path,
		Headers: headers,
		Body:    body,
	}
	resp, err := hostapi.HTTPDoWithContext(ctx, req)
	if err != nil || (resp != nil && resp.StatusCode >= 500) {
		resp, err = hostapi.HTTPDoWithContext(ctx, req)
	}
	if err != nil {
		return page, fmt.Errorf("Kiro profile discovery unavailable: %s: %w", ep.region, err)
	}
	if !ep.awsJSON && next == "" && (resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed) {
		ep.awsJSON = true
		return ep.fetchPage(ctx, c, cfg, next)
	}
	if resp.StatusCode != http.StatusOK {
		return page, fmt.Errorf("Kiro profile discovery failed: %s HTTP %d", ep.region, resp.StatusCode)
	}
	if json.Unmarshal(resp.Body, &page) != nil || page.Profiles == nil {
		return page, errors.New("Kiro returned an invalid profile list")
	}
	return page, nil
}

var errProfileRejected = errors.New("Kiro rejected the profile ARN. Check the ARN and the account assignment")
