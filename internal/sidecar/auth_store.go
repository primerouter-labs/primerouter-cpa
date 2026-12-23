package sidecar

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/facts"
	kiroconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/kiro4cpa/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kiro4cpa/kiro"
	kiromodels "github.com/router-for-me/CLIProxyAPI/v8/internal/kiro4cpa/models"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// AuthUpsertRequest matches the frozen PUT /internal/auth/{auth_id} contract.
type AuthUpsertRequest struct {
	AccountKey       string         `json:"account_key"`
	ChannelCode      string         `json:"channel_code"`
	Provider         string         `json:"provider"`
	TokenRevision    int64          `json:"token_revision"`
	RefreshOwner     string         `json:"refresh_owner"`
	ProxyURL         string         `json:"proxy_url"`
	AuthJSON         map[string]any `json:"auth_json"`
	DiscoveredModels []string       `json:"discovered_models,omitempty"`
}

// AuthSummary matches items[] returned by GET /internal/auth.
type AuthSummary struct {
	AuthID        string `json:"auth_id"`
	AccountKey    string `json:"account_key"`
	ChannelCode   string `json:"channel_code"`
	Provider      string `json:"provider"`
	TokenRevision int64  `json:"token_revision"`
}

// StoredAuth holds the complete unredacted in-memory credential record for an auth_id.
type StoredAuth struct {
	AuthID        string
	AccountKey    string
	ChannelCode   string
	Provider      string
	TokenRevision int64
	RefreshOwner  string
	ProxyURL          string
	AuthJSON          map[string]any
	RawAuthJSON       []byte
	DiscoveredCatalog []kiromodels.UpstreamModel
	CatalogConfig     kiroconfig.PluginConfig
}

// AuthStore manages synchronous in-memory auth upserts/deletes synced to coreManager & ModelRegistry.
type AuthStore struct {
	mu          sync.RWMutex
	items       map[string]*StoredAuth
	coreManager *coreauth.Manager
}

// NewAuthStore initializes an empty in-memory AuthStore.
func NewAuthStore(coreManager *coreauth.Manager) *AuthStore {
	return &AuthStore{
		items:       make(map[string]*StoredAuth),
		coreManager: coreManager,
	}
}

// Upsert validates and synchronously registers/updates an auth entry in memory.
func (s *AuthStore) Upsert(ctx context.Context, authID string, req AuthUpsertRequest) error {
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return fmt.Errorf("auth_id is required")
	}
	provider := strings.ToLower(strings.TrimSpace(req.Provider))
	if provider != "kiro" {
		return fmt.Errorf("unsupported provider %q (expected kiro)", req.Provider)
	}
	if req.AuthJSON == nil {
		return fmt.Errorf("auth_json is required")
	}

	rawBytes, err := json.Marshal(req.AuthJSON)
	if err != nil {
		return fmt.Errorf("marshal auth_json: %w", err)
	}

	if _, _, errParse := kiro.ParseAuthJSON(rawBytes); errParse != nil {
		return errParse
	}
	attrs := map[string]string{
		"account_key":     req.AccountKey,
		"channel_code":    req.ChannelCode,
		"refresh_owner":   req.RefreshOwner,
		"disable_cooling": "true",
		"raw_auth_json":   string(rawBytes),
	}
	runtimeAuth := &coreauth.Auth{
		ID:         authID,
		Provider:   "kiro",
		ProxyURL:   strings.TrimSpace(req.ProxyURL),
		Metadata:   cloneAuthMap(req.AuthJSON),
		Attributes: attrs,
	}
	regModels := kiromodels.GetDefaultRegistryModels()

	skipCtx := coreauth.WithSkipPersist(ctx)

	s.mu.Lock()
	defer s.mu.Unlock()

	previous := s.items[authID]
	sameBinding := previous != nil && previous.AccountKey == req.AccountKey && previous.ChannelCode == req.ChannelCode && previous.Provider == provider
	var preservedCatalog []kiromodels.UpstreamModel
	var preservedCatalogCfg kiroconfig.PluginConfig
	if sameBinding && len(previous.DiscoveredCatalog) > 0 {
		preservedCatalog = append([]kiromodels.UpstreamModel(nil), previous.DiscoveredCatalog...)
		preservedCatalogCfg = previous.CatalogConfig
		runtimeAuth.Metadata = kiro.AttachStoredCatalog(runtimeAuth.Metadata, preservedCatalog, time.Now(), preservedCatalogCfg)
	}

	_, existed := s.coreManager.GetByID(authID)
	if existed {
		if _, errUpd := s.coreManager.Update(skipCtx, runtimeAuth); errUpd != nil {
			return fmt.Errorf("update core auth: %w", errUpd)
		}
	} else {
		if _, errReg := s.coreManager.Register(skipCtx, runtimeAuth); errReg != nil {
			return fmt.Errorf("register core auth: %w", errReg)
		}
	}
	// A token update for the same binding preserves its discovered models unless new discovered_models are supplied.
	if hasNonEmptyModel(req.DiscoveredModels) {
		baseModels := regModels
		if len(preservedCatalog) > 0 {
			baseModels = append(kiromodels.ToRegistryModels(preservedCatalog), regModels...)
		}
		registry.GetGlobalRegistry().RegisterClient(authID, provider, mergeModelInfos(provider, baseModels, req.DiscoveredModels))
	} else if !sameBinding {
		registry.GetGlobalRegistry().RegisterClient(authID, provider, regModels)
	}
	s.coreManager.RefreshSchedulerEntry(authID)

	s.items[authID] = &StoredAuth{
		AuthID:            authID,
		AccountKey:        req.AccountKey,
		ChannelCode:       req.ChannelCode,
		Provider:          provider,
		TokenRevision:     req.TokenRevision,
		RefreshOwner:      req.RefreshOwner,
		ProxyURL:          strings.TrimSpace(req.ProxyURL),
		AuthJSON:          cloneAuthMap(req.AuthJSON),
		RawAuthJSON:       rawBytes,
		DiscoveredCatalog: preservedCatalog,
		CatalogConfig:     preservedCatalogCfg,
	}
	return nil
}

// Delete removes authID synchronously from memory, ModelRegistry, and coreManager.
func (s *AuthStore) Delete(ctx context.Context, authID string) bool {
	authID = strings.TrimSpace(authID)
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.items[authID]
	delete(s.items, authID)
	registry.GetGlobalRegistry().UnregisterClient(authID)
	s.coreManager.Remove(coreauth.WithSkipPersist(ctx), authID)
	return ok
}

// Get returns a snapshot of StoredAuth for authID.
func (s *AuthStore) Get(authID string) (*StoredAuth, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	item, ok := s.items[strings.TrimSpace(authID)]
	if !ok || item == nil {
		return nil, false
	}
	copyItem := *item
	copyItem.AuthJSON = cloneAuthMap(item.AuthJSON)
	copyItem.RawAuthJSON = append([]byte(nil), item.RawAuthJSON...)
	return &copyItem, true
}

// List returns sorted AuthSummary items without leaking secrets.
func (s *AuthStore) List() []AuthSummary {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]AuthSummary, 0, len(s.items))
	for _, item := range s.items {
		out = append(out, AuthSummary{
			AuthID:        item.AuthID,
			AccountKey:    item.AccountKey,
			ChannelCode:   item.ChannelCode,
			Provider:      item.Provider,
			TokenRevision: item.TokenRevision,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].AuthID < out[j].AuthID
	})
	return out
}

// Count returns the number of loaded credentials.
func (s *AuthStore) Count() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.items)
}

// Probe executes a real upstream probe for authID via its configured proxy_url.
func (s *AuthStore) Probe(ctx context.Context, authID string, errorRules []facts.ErrorRule) (any, int, error) {
	item, ok := s.Get(authID)
	if !ok {
		return nil, http.StatusNotFound, fmt.Errorf("auth_id not loaded")
	}
	res, err := kiro.Probe(ctx, item.RawAuthJSON, item.ProxyURL, errorRules)
	if err != nil {
		return nil, http.StatusBadGateway, err
	}
	if res.OK && res.DiscoveredProfileArn != "" {
		s.applyDiscoveredProfileArn(ctx, authID, item.AccountKey, item.ChannelCode, "kiro", res.DiscoveredProfileArn)
	}
	if res.OK && (len(res.Models) > 0 || len(res.UpstreamModels) > 0) {
		s.registerProbedCatalog(ctx, authID, item.AccountKey, item.ChannelCode, "kiro", res.UpstreamModels, res.Models, res.CatalogConfig)
	}
	return res, http.StatusOK, nil
}

func (s *AuthStore) applyDiscoveredProfileArn(ctx context.Context, authID, accountKey, channelCode, provider, profileArn string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item, stillLoaded := s.items[authID]
	if !stillLoaded || item == nil || item.AccountKey != accountKey || item.ChannelCode != channelCode || item.Provider != provider {
		return
	}
	item.AuthJSON = cloneAuthMap(item.AuthJSON)
	item.AuthJSON["profileArn"] = profileArn
	if rawBytes, err := json.Marshal(item.AuthJSON); err == nil {
		item.RawAuthJSON = rawBytes
		if existing, ok := s.coreManager.GetByID(authID); ok && existing != nil {
			updated := existing.Clone()
			if updated.Metadata == nil {
				updated.Metadata = map[string]any{}
			}
			updated.Metadata["profileArn"] = profileArn
			if updated.Attributes == nil {
				updated.Attributes = map[string]string{}
			}
			updated.Attributes["raw_auth_json"] = string(rawBytes)
			_, _ = s.coreManager.Update(coreauth.WithSkipPersist(ctx), updated)
		}
	}
}

func hasNonEmptyModel(ids []string) bool {
	for _, id := range ids {
		if strings.TrimSpace(id) != "" {
			return true
		}
	}
	return false
}

func mergeModelInfos(provider string, base []*registry.ModelInfo, extraIDs []string) []*registry.ModelInfo {
	seen := make(map[string]struct{}, len(base)+len(extraIDs))
	merged := make([]*registry.ModelInfo, 0, len(base)+len(extraIDs))
	for _, m := range base {
		if m == nil || strings.TrimSpace(m.ID) == "" {
			continue
		}
		seen[m.ID] = struct{}{}
		merged = append(merged, m)
	}
	for _, id := range extraIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		merged = append(merged, &registry.ModelInfo{
			ID:          id,
			Object:      "model",
			OwnedBy:     provider,
			Type:        provider,
			DisplayName: id,
			UserDefined: true,
		})
	}
	return merged
}

func (s *AuthStore) registerProbedCatalog(ctx context.Context, authID, accountKey, channelCode, provider string, upstream []kiromodels.UpstreamModel, extraIDs []string, catalogCfg kiroconfig.PluginConfig) {
	base := kiromodels.GetDefaultRegistryModels()
	if len(upstream) > 0 {
		base = append(kiromodels.ToRegistryModels(upstream), base...)
	}
	merged := mergeModelInfos(provider, base, extraIDs)
	s.mu.Lock()
	defer s.mu.Unlock()
	item, stillLoaded := s.items[authID]
	if !stillLoaded || item == nil || item.AccountKey != accountKey || item.ChannelCode != channelCode || item.Provider != provider {
		return
	}
	if len(upstream) > 0 {
		item.DiscoveredCatalog = append([]kiromodels.UpstreamModel(nil), upstream...)
		item.CatalogConfig = catalogCfg
		if existing, ok := s.coreManager.GetByID(authID); ok && existing != nil {
			updated := existing.Clone()
			updated.Metadata = kiro.AttachStoredCatalog(updated.Metadata, item.DiscoveredCatalog, time.Now(), catalogCfg)
			_, _ = s.coreManager.Update(coreauth.WithSkipPersist(ctx), updated)
		}
	}
	registry.GetGlobalRegistry().RegisterClient(authID, provider, merged)
	s.coreManager.RefreshSchedulerEntry(authID)
}

// Refresh executes an explicit OAuth refresh for authID, refusing if refresh_owner == "officialClient".
func (s *AuthStore) Refresh(ctx context.Context, authID string, errorRules []facts.ErrorRule) (any, int, error) {
	item, ok := s.Get(authID)
	if !ok {
		return nil, http.StatusNotFound, fmt.Errorf("auth_id not loaded")
	}
	if strings.EqualFold(strings.TrimSpace(item.RefreshOwner), "officialClient") {
		return map[string]any{
			"ok":    false,
			"error": "refresh refused: refresh_owner is officialClient",
		}, http.StatusConflict, nil
	}
	res, err := kiro.RefreshToken(ctx, item.RawAuthJSON, item.ProxyURL, errorRules)
	if err != nil {
		return nil, http.StatusBadGateway, err
	}
	return res, http.StatusOK, nil
}

func cloneAuthMap(src map[string]any) map[string]any {
	if src == nil {
		return map[string]any{}
	}
	raw, err := json.Marshal(src)
	if err != nil {
		return map[string]any{}
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil || out == nil {
		return map[string]any{}
	}
	return out
}
