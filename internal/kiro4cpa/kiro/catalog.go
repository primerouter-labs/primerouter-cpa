package kiro

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/kiro4cpa/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kiro4cpa/hostapi"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kiro4cpa/models"
)

const (
	catalogKey    = "kiro4cpa_models"
	maxModelPages = 10
)

// FetchModelCatalog queries Kiro ListAvailableModels with context & proxy transport.
func FetchModelCatalog(ctx context.Context, c Credential, cfg config.PluginConfig) ([]models.UpstreamModel, *hostapi.HTTPResponse, error) {
	headers := managementHeaders(c, cfg, cfg.ClientVersion)
	attempts, err := managementTargets(c)
	if err != nil {
		return nil, nil, err
	}

	var lastResp *hostapi.HTTPResponse
	var lastErr error
	for idx, att := range attempts {
		all, resp, err := fetchModelCatalogPages(ctx, c, cfg, att.region, att.profileArn, headers)
		if resp != nil {
			lastResp = resp
		}
		if err == nil {
			return all, lastResp, nil
		}
		lastErr = err

		var up *UpstreamError
		if errors.As(err, &up) {
			if up.Kind == ErrTokenInvalid || unsupportedManagementVersion(up.Status, []byte(up.Body)) {
				return nil, lastResp, err
			}
			if profileRejected(c, up) {
				return nil, lastResp, err
			}
			shouldRetry := up.Status == http.StatusForbidden ||
				(up.Status == http.StatusBadRequest &&
					(strings.Contains(up.Body, "Invalid profileArn") || strings.Contains(up.Body, "Improperly formed request")))
			if shouldRetry && idx+1 < len(attempts) {
				continue
			}
		}
		break
	}
	return nil, lastResp, lastErr
}

func fetchModelCatalogPages(ctx context.Context, c Credential, cfg config.PluginConfig, region, profileArn string, headers map[string][]string) ([]models.UpstreamModel, *hostapi.HTTPResponse, error) {
	var all []models.UpstreamModel
	var lastResp *hostapi.HTTPResponse
	nextToken := ""
	for page := 0; page < maxModelPages; page++ {
		resp, err := hostapi.HTTPDoWithContext(ctx, hostapi.HTTPRequest{
			Method:  http.MethodGet,
			URL:     listModelsURLWith(c, cfg, region, profileArn, nextToken),
			Headers: headers,
		})
		if resp != nil {
			lastResp = resp
		}
		if err != nil {
			return nil, lastResp, err
		}
		if resp.StatusCode != http.StatusOK {
			if unsupportedManagementVersion(resp.StatusCode, resp.Body) {
				return nil, lastResp, managementVersionError(cfg.ClientVersion)
			}
			return nil, lastResp, classifyUpstream(resp.StatusCode, resp.Body)
		}
		var body struct {
			Models []struct {
				models.UpstreamModel
				Schema     any `json:"additionalModelRequestFieldsSchema"`
				Multiplier any `json:"rateMultiplier"`
				Unit       any `json:"rateUnit"`
			} `json:"models"`
			NextToken string `json:"nextToken"`
		}
		if err := json.Unmarshal(resp.Body, &body); err != nil {
			return nil, lastResp, fmt.Errorf("decode kiro models: %w", err)
		}
		for _, entry := range body.Models {
			if multiplier, ok := entry.Multiplier.(float64); ok && multiplier >= 0 {
				entry.RateMultiplier = &multiplier
			}
			if unit, ok := entry.Unit.(string); ok {
				entry.RateUnit = models.RateUnit(unit)
			}
			// Store only the enum, not the full schema in every credential.
			entry.SupportedEfforts = schemaEfforts(entry.Schema)
			all = append(all, entry.UpstreamModel)
		}
		if body.NextToken == "" {
			if len(all) == 0 {
				return nil, lastResp, errors.New("kiro returned an empty model list")
			}
			return all, lastResp, nil
		}
		nextToken = body.NextToken
	}
	return nil, lastResp, fmt.Errorf("kiro model list exceeded %d pages", maxModelPages)
}

func catalogEfforts(fields map[string]any, modelID string) []string {
	if !strings.HasPrefix(modelID, "claude-") {
		return nil
	}
	catalog, _ := catalogFrom(fields)
	for _, model := range catalog {
		if strings.EqualFold(strings.TrimSpace(model.ModelID), modelID) {
			return model.SupportedEfforts
		}
	}
	return nil
}

type storedCatalog struct {
	APIDomain string                 `json:"apiDomain"`
	FetchedAt string                 `json:"fetchedAt"`
	Models    []models.UpstreamModel `json:"models"`
}

func withCatalog(fields map[string]any, catalog []models.UpstreamModel, now time.Time, cfg config.PluginConfig) map[string]any {
	out := cloneMap(fields)
	// Use the request's config snapshot, not the current domain: a refresh may
	// finish after a domain switch. Readers ignore catalogues from another domain.
	out[catalogKey] = storedCatalog{APIDomain: cfg.EffectiveAPIDomain(), FetchedAt: now.UTC().Format(time.RFC3339), Models: catalog}
	return out
}

// AttachStoredCatalog attaches a domain-tagged Kiro model catalog snapshot to auth metadata.
func AttachStoredCatalog(fields map[string]any, catalog []models.UpstreamModel, now time.Time, cfg config.PluginConfig) map[string]any {
	return withCatalog(fields, catalog, now, cfg)
}

func catalogFrom(fields map[string]any) ([]models.UpstreamModel, bool) {
	if fields == nil {
		return nil, false
	}
	raw, ok := fields[catalogKey]
	if !ok {
		return nil, false
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, false
	}
	var stored storedCatalog
	if json.Unmarshal(b, &stored) != nil || len(stored.Models) == 0 {
		return nil, false
	}
	// Catalogues written before domain support came from the AWS endpoint.
	if firstNonEmpty(stored.APIDomain, "amazonaws") != config.Get().EffectiveAPIDomain() {
		return nil, false
	}
	return stored.Models, true
}
