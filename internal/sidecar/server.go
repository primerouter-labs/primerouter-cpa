package sidecar

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/facts"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kiro4cpa/kiro"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/openai"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/httptransport"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
	_ "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator/builtin"
)

const (
	headerInternalSecret = "X-PR-Internal-Secret"
	headerAuthID         = "X-PR-Auth-Id"
	headerRequestID      = "X-PR-Request-Id"
	headerTraceparent    = "traceparent"
)

// ServerConfig configures the UDS-only CPA sidecar server.
type ServerConfig struct {
	UDSPath    string
	AuthSecret string
	Version    string
	GitCommit  string
}

// Server serves the Worker <-> CPA Sidecar v1 UDS HTTP/JSON API.
type Server struct {
	cfg           ServerConfig
	coreManager   *coreauth.Manager
	baseHandlers  *handlers.BaseAPIHandler
	openaiHandler *openai.OpenAIAPIHandler
	respHandler   *openai.OpenAIResponsesAPIHandler
	claudeHandler *claude.ClaudeCodeAPIHandler
	configMgr     *ConfigManager
	authStore     *AuthStore
	factsStore    *facts.Store
	router        *gin.Engine
}

type proxyRoundTripperProvider struct {
	mu    sync.RWMutex
	cache map[string]http.RoundTripper
}

func newProxyRoundTripperProvider() *proxyRoundTripperProvider {
	return &proxyRoundTripperProvider{cache: make(map[string]http.RoundTripper)}
}

func (p *proxyRoundTripperProvider) RoundTripperFor(auth *coreauth.Auth) http.RoundTripper {
	if auth == nil {
		return nil
	}
	proxyStr := strings.TrimSpace(auth.ProxyURL)
	if proxyStr == "" {
		return nil
	}
	p.mu.RLock()
	rt := p.cache[proxyStr]
	p.mu.RUnlock()
	if rt != nil {
		return rt
	}
	transport, _, err := proxyutil.BuildHTTPTransport(proxyStr)
	if err != nil {
		WriteJSONLog("error", "failed to build proxy transport", LogFields{
			Event: "proxy_transport",
			Error: err.Error(),
		})
		return nil
	}
	if transport == nil {
		return nil
	}
	p.mu.Lock()
	p.cache[proxyStr] = transport
	p.mu.Unlock()
	return transport
}

// NewServer constructs a sidecar server with strictly isolated in-memory state.
func NewServer(cfg ServerConfig) *Server {
	gin.SetMode(gin.ReleaseMode)

	coreManager := coreauth.NewManager(nil, &PinnedSelector{}, nil)
	coreManager.SetRoundTripperProvider(newProxyRoundTripperProvider())
	coreManager.SetRetryConfig(0, 0, 1)
	coreauth.SetQuotaCooldownDisabled(true)

	baseHandlers := handlers.NewBaseAPIHandlers(&config.SDKConfig{}, coreManager)
	authStore := NewAuthStore(coreManager)
	baseHandlers.SetModelRouterHost(&pinnedModelRouter{authStore: authStore})
	configMgr := NewConfigManager(coreManager, baseHandlers)
	coreManager.RegisterExecutor(WrapExecutor(kiro.NewExecutor()))

	s := &Server{
		cfg:           cfg,
		coreManager:   coreManager,
		baseHandlers:  baseHandlers,
		openaiHandler: openai.NewOpenAIAPIHandler(baseHandlers),
		respHandler:   openai.NewOpenAIResponsesAPIHandler(baseHandlers),
		claudeHandler: claude.NewClaudeCodeAPIHandler(baseHandlers),
		configMgr:     configMgr,
		authStore:     authStore,
		factsStore:    facts.NewStore(),
	}
	s.router = s.buildRouter()
	return s
}

type pinnedModelRouter struct {
	authStore *AuthStore
}

func (r *pinnedModelRouter) HasModelRouters() bool {
	return true
}

func (r *pinnedModelRouter) RouteModel(ctx context.Context, request pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
	if r == nil || r.authStore == nil || ctx == nil {
		return pluginapi.ModelRouteResponse{}, false
	}
	ginCtx, ok := ctx.Value("gin").(*gin.Context)
	if !ok || ginCtx == nil {
		return pluginapi.ModelRouteResponse{}, false
	}
	authID := strings.TrimSpace(ginCtx.GetHeader(headerAuthID))
	if authID == "" {
		return pluginapi.ModelRouteResponse{}, false
	}
	item, found := r.authStore.Get(authID)
	if !found || item == nil {
		return pluginapi.ModelRouteResponse{}, false
	}
	decision := pluginapi.ModelRouteResponse{
		Handled:    true,
		TargetKind: pluginapi.ModelRouteTargetProvider,
		Target:     item.Provider,
	}
	return decision, true
}

func (s *Server) buildRouter() *gin.Engine {
	r := gin.New()
	r.Use(gin.Recovery())
	r.Use(s.requireInternalSecretMiddleware())

	internal := r.Group("/internal")
	{
		internal.GET("/health", s.handleHealth)
		internal.PUT("/config", s.handlePutConfig)
		internal.GET("/auth", s.handleListAuth)
		internal.PUT("/auth/:auth_id", s.handlePutAuth)
		internal.DELETE("/auth/:auth_id", s.handleDeleteAuth)
		internal.POST("/auth/:auth_id/probe", s.handleProbeAuth)
		internal.POST("/auth/:auth_id/refresh", s.handleRefreshAuth)
		internal.GET("/requests/:request_id/facts", s.handleGetRequestFacts)
	}

	r.POST("/v1/chat/completions", s.handleDataPlane("chat_completions", s.openaiHandler.ChatCompletions))
	r.POST("/v1/responses", s.handleDataPlane("responses", s.respHandler.Responses))
	r.POST("/v1/messages", s.handleDataPlane("messages", s.claudeHandler.ClaudeMessages))

	return r
}

func (s *Server) requireInternalSecretMiddleware() gin.HandlerFunc {
	expected := []byte(s.cfg.AuthSecret)
	return func(c *gin.Context) {
		got := []byte(c.GetHeader(headerInternalSecret))
		if len(expected) == 0 || subtle.ConstantTimeCompare(got, expected) != 1 {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
				"ok":    false,
				"error": "unauthorized",
			})
			return
		}
		c.Next()
	}
}

func (s *Server) handleHealth(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"ok":                true,
		"version":           s.cfg.Version,
		"git_commit":        s.cfg.GitCommit,
		"loaded_auth_count": s.authStore.Count(),
		"providers":         []string{"kiro"},
	})
}

func (s *Server) handlePutConfig(c *gin.Context) {
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		WriteJSONLog("warn", "failed to read config payload", LogFields{Event: "config_reload", Error: err.Error()})
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": err.Error()})
		return
	}
	rev, errReload := s.configMgr.ReloadYAML(body)
	if errReload != nil {
		WriteJSONLog("warn", "config validation failed", LogFields{Event: "config_reload", Error: errReload.Error()})
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": errReload.Error()})
		return
	}
	WriteJSONLog("info", fmt.Sprintf("config reloaded revision %d", rev), LogFields{Event: "config_reload"})
	c.JSON(http.StatusOK, gin.H{"ok": true, "revision": rev})
}

func (s *Server) handleListAuth(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"items": s.authStore.List()})
}

func (s *Server) handlePutAuth(c *gin.Context) {
	authID := strings.TrimSpace(c.Param("auth_id"))
	var req AuthUpsertRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": err.Error()})
		return
	}
	if err := s.authStore.Upsert(c.Request.Context(), authID, req); err != nil {
		WriteJSONLog("warn", "auth upsert rejected", LogFields{
			Event:       "auth_upsert",
			AccountKey:  req.AccountKey,
			ChannelCode: req.ChannelCode,
			Error:       err.Error(),
		})
		c.JSON(http.StatusBadRequest, gin.H{"ok": false, "error": err.Error()})
		return
	}
	WriteJSONLog("info", "auth upserted", LogFields{
		Event:       "auth_upsert",
		AccountKey:  req.AccountKey,
		ChannelCode: req.ChannelCode,
	})
	c.JSON(http.StatusOK, gin.H{"ok": true, "auth_id": authID})
}

func (s *Server) handleDeleteAuth(c *gin.Context) {
	authID := strings.TrimSpace(c.Param("auth_id"))
	item, _ := s.authStore.Get(authID)
	deleted := s.authStore.Delete(c.Request.Context(), authID)
	f := LogFields{Event: "auth_delete"}
	if item != nil {
		f.AccountKey = item.AccountKey
		f.ChannelCode = item.ChannelCode
	}
	WriteJSONLog("info", "auth deleted", f)
	c.JSON(http.StatusOK, gin.H{"ok": true, "auth_id": authID, "deleted": deleted})
}

func (s *Server) handleProbeAuth(c *gin.Context) {
	authID := strings.TrimSpace(c.Param("auth_id"))
	item, _ := s.authStore.Get(authID)
	res, status, err := s.authStore.Probe(c.Request.Context(), authID, s.configMgr.ErrorRules())
	f := LogFields{Event: "auth_probe"}
	if item != nil {
		f.AccountKey = item.AccountKey
		f.ChannelCode = item.ChannelCode
	}
	if err != nil {
		f.Error = err.Error()
		WriteJSONLog("warn", "auth probe failed", f)
		c.JSON(status, gin.H{"ok": false, "error": err.Error()})
		return
	}
	WriteJSONLog("info", "auth probe completed", f)
	c.JSON(status, res)
}

func (s *Server) handleRefreshAuth(c *gin.Context) {
	authID := strings.TrimSpace(c.Param("auth_id"))
	item, _ := s.authStore.Get(authID)
	res, status, err := s.authStore.Refresh(c.Request.Context(), authID, s.configMgr.ErrorRules())
	f := LogFields{Event: "auth_refresh"}
	if item != nil {
		f.AccountKey = item.AccountKey
		f.ChannelCode = item.ChannelCode
	}
	if err != nil {
		f.Error = err.Error()
		WriteJSONLog("warn", "auth refresh failed", f)
		c.JSON(status, gin.H{"ok": false, "error": err.Error()})
		return
	}
	WriteJSONLog("info", "auth refresh completed", f)
	c.JSON(status, res)
}

func (s *Server) handleGetRequestFacts(c *gin.Context) {
	requestID := strings.TrimSpace(c.Param("request_id"))
	snap, ok := s.factsStore.Pop(c.Request.Context(), requestID)
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"ok": false, "error": "request facts not found"})
		return
	}
	c.JSON(http.StatusOK, snap)
}

func (s *Server) handleDataPlane(routeName string, next gin.HandlerFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		authID := strings.TrimSpace(c.GetHeader(headerAuthID))
		requestID := strings.TrimSpace(c.GetHeader(headerRequestID))
		traceparent := strings.TrimSpace(c.GetHeader(headerTraceparent))
		if authID == "" || requestID == "" {
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{
				"ok":    false,
				"error": "X-PR-Auth-Id and X-PR-Request-Id headers are required",
			})
			return
		}
		item, ok := s.authStore.Get(authID)
		if !ok {
			c.AbortWithStatusJSON(http.StatusNotFound, gin.H{
				"ok":    false,
				"error": "auth_id not loaded",
			})
			return
		}

		start := time.Now()
		rec := s.factsStore.Start(requestID, authID, item.Provider, s.configMgr.ErrorRules())
		c.Set(facts.GinRecorderKey(), rec)
		ctx := c.Request.Context()
		ctx = handlers.WithPinnedAuthID(ctx, authID)
		ctx = facts.ContextWithRecorder(ctx, rec)
		ctx = httptransport.WithDecorator(ctx, FactsRoundTripperDecorator(rec))
		ctx = coreauth.WithSkipPersist(ctx)
		if traceparent != "" {
			c.Request.Header.Set(headerTraceparent, traceparent)
		}
		c.Request = c.Request.WithContext(ctx)

		WriteJSONLog("info", fmt.Sprintf("dispatching %s", routeName), LogFields{
			Event:       "request_start",
			RequestID:   requestID,
			AccountKey:  item.AccountKey,
			ChannelCode: item.ChannelCode,
		})

		defer func() {
			rec.Finalize(http.StatusInternalServerError, nil, ctx.Err())
		}()

		next(c)

		rec.Finalize(c.Writer.Status(), nil, ctx.Err())
		snap := rec.Snapshot()
		WriteJSONLog("info", fmt.Sprintf("finished %s status=%d upstream_status=%d terminal=%s duration_ms=%d",
			routeName, c.Writer.Status(), snap.UpstreamStatus, snap.TerminalState, time.Since(start).Milliseconds()),
			LogFields{
				Event:       "request_finish",
				RequestID:   requestID,
				AccountKey:  item.AccountKey,
				ChannelCode: item.ChannelCode,
				Error:       snap.UpstreamErrorCode,
			},
		)
	}
}

// Serve binds solely to the Unix domain socket at cfg.UDSPath and serves until ctx cancels.
func (s *Server) Serve(ctx context.Context) error {
	udsPath := strings.TrimSpace(s.cfg.UDSPath)
	if udsPath == "" {
		return fmt.Errorf("empty UDS path")
	}
	if dir := filepath.Dir(udsPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create UDS directory: %w", err)
		}
	}
	if info, err := os.Stat(udsPath); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return fmt.Errorf("uds path exists and is not a socket: %s", udsPath)
		}
		if errRem := os.Remove(udsPath); errRem != nil {
			return fmt.Errorf("remove stale socket: %w", errRem)
		}
	}

	listener, err := net.Listen("unix", udsPath)
	if err != nil {
		return fmt.Errorf("listen unix %s: %w", udsPath, err)
	}
	if errChmod := os.Chmod(udsPath, 0o600); errChmod != nil {
		_ = listener.Close()
		_ = os.Remove(udsPath)
		return fmt.Errorf("chmod unix socket: %w", errChmod)
	}

	httpServer := &http.Server{
		Handler: s.router,
	}

	WriteJSONLog("info", fmt.Sprintf("listening on unix:%s", udsPath), LogFields{
		Event: "startup",
	})

	errCh := make(chan error, 1)
	go func() {
		errServe := httpServer.Serve(listener)
		if errServe != nil && !errors.Is(errServe, http.ErrServerClosed) {
			errCh <- errServe
			return
		}
		errCh <- nil
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
		_ = os.Remove(udsPath)
		return <-errCh
	case errServe := <-errCh:
		_ = os.Remove(udsPath)
		return errServe
	}
}
