package sidecar

import (
	"fmt"
	"strings"
	"sync"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/facts"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"gopkg.in/yaml.v3"
)

// ConfigManager owns atomic YAML config validation and live in-memory hot-reload.
type ConfigManager struct {
	mu           sync.RWMutex
	cfg          *internalconfig.Config
	errorRules   []facts.ErrorRule
	revision     int64
	coreManager  *coreauth.Manager
	baseHandlers *handlers.BaseAPIHandler
}

// NewConfigManager creates a ConfigManager with a locked-down default config.
func NewConfigManager(coreManager *coreauth.Manager, baseHandlers *handlers.BaseAPIHandler) *ConfigManager {
	cfg := defaultSidecarConfig()
	coreauth.SetQuotaCooldownDisabled(true)
	coreManager.SetConfig(cfg)
	coreManager.SetRetryConfig(0, 0, 1)
	baseHandlers.UpdateClients(&cfg.SDKConfig)
	return &ConfigManager{
		cfg:          cfg,
		revision:     0,
		coreManager:  coreManager,
		baseHandlers: baseHandlers,
	}
}

func defaultSidecarConfig() *internalconfig.Config {
	cfg := &internalconfig.Config{}
	applySecurityLocks(cfg)
	return cfg
}

// applySecurityLocks enforces sidecar invariants regardless of submitted YAML fields.
func applySecurityLocks(cfg *internalconfig.Config) {
	cfg.Port = 0
	cfg.Host = ""
	cfg.AuthDir = ""
	cfg.Debug = false
	cfg.RequestLog = false
	cfg.LoggingToFile = false
	cfg.UsageStatisticsEnabled = false
	cfg.CommercialMode = false
	cfg.DisableCooling = true
	cfg.RequestRetry = 0
	cfg.MaxRetryCredentials = 1
	cfg.MaxRetryInterval = 0
	cfg.RemoteManagement = internalconfig.RemoteManagement{
		AllowRemote: false,
		SecretKey:   "",
	}
	cfg.APIKeys = nil
	cfg.TLS = internalconfig.TLSConfig{}
}

// ReloadYAML parses and validates raw YAML bytes in memory and atomically updates runtime state.
func (cm *ConfigManager) ReloadYAML(rawYAML []byte) (int64, error) {
	sanitizedYAML, rules, errExtract := extractAndValidateErrorRules(rawYAML)
	if errExtract != nil {
		return 0, fmt.Errorf("invalid yaml config: %w", errExtract)
	}
	cfg, err := internalconfig.ParseConfigBytes(sanitizedYAML)
	if err != nil {
		return 0, fmt.Errorf("invalid yaml config: %w", err)
	}
	if cfg == nil {
		cfg = &internalconfig.Config{}
	}
	applySecurityLocks(cfg)

	cm.mu.Lock()
	defer cm.mu.Unlock()
	cm.revision++
	rev := cm.revision
	cm.cfg = cfg
	cm.errorRules = rules

	coreauth.SetQuotaCooldownDisabled(true)
	cm.coreManager.SetConfig(cfg)
	cm.coreManager.SetOAuthModelAlias(cfg.OAuthModelAlias)
	cm.coreManager.SetRetryConfig(0, 0, 1)
	cm.baseHandlers.UpdateClients(&cfg.SDKConfig)

	return rev, nil
}

// ErrorRules returns a snapshot of the active Relay-pushed YAML error-rules.
func (cm *ConfigManager) ErrorRules() []facts.ErrorRule {
	cm.mu.RLock()
	defer cm.mu.RUnlock()
	if len(cm.errorRules) == 0 {
		return nil
	}
	out := make([]facts.ErrorRule, len(cm.errorRules))
	copy(out, cm.errorRules)
	return out
}

func extractAndValidateErrorRules(rawYAML []byte) ([]byte, []facts.ErrorRule, error) {
	if strings.TrimSpace(string(rawYAML)) == "" {
		return rawYAML, nil, nil
	}
	var rawMap map[string]any
	if err := yaml.Unmarshal(rawYAML, &rawMap); err != nil {
		return nil, nil, err
	}
	if rawMap == nil {
		return rawYAML, nil, nil
	}
	rawRules, hasRules := rawMap["error-rules"]
	if !hasRules {
		return rawYAML, nil, nil
	}
	var rules []facts.ErrorRule
	if rawRules != nil {
		rulesYAML, errMarshal := yaml.Marshal(rawRules)
		if errMarshal != nil {
			return nil, nil, fmt.Errorf("marshal error-rules: %w", errMarshal)
		}
		if errUnmarshal := yaml.Unmarshal(rulesYAML, &rules); errUnmarshal != nil {
			return nil, nil, fmt.Errorf("decode error-rules: %w", errUnmarshal)
		}
		var errCompile error
		rules, errCompile = facts.CompileErrorRules(rules)
		if errCompile != nil {
			return nil, nil, errCompile
		}
	}
	delete(rawMap, "error-rules")
	sanitized, errOut := yaml.Marshal(rawMap)
	if errOut != nil {
		return nil, nil, fmt.Errorf("re-encode yaml without error-rules: %w", errOut)
	}
	return sanitized, rules, nil
}

// CurrentRevision returns the latest successfully applied config revision.
func (cm *ConfigManager) CurrentRevision() int64 {
	cm.mu.RLock()
	defer cm.mu.RUnlock()
	return cm.revision
}
