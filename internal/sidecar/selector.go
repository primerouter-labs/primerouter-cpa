package sidecar

import (
	"context"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// PinnedSelector enforces strict 1:1 auth pinning via X-PR-Auth-Id (PinnedAuthMetadataKey).
// It performs zero failover and never selects any other credential.
type PinnedSelector struct{}

// Pick selects solely the pinned auth ID from opts.Metadata or the embedded Gin request header,
// returning an error if absent or missing.
func (s *PinnedSelector) Pick(ctx context.Context, _ string, _ string, opts cliproxyexecutor.Options, auths []*coreauth.Auth) (*coreauth.Auth, error) {
	pinnedID := ""
	if len(opts.Metadata) > 0 {
		if raw, ok := opts.Metadata[cliproxyexecutor.PinnedAuthMetadataKey]; ok && raw != nil {
			if str, okStr := raw.(string); okStr {
				pinnedID = strings.TrimSpace(str)
			}
		}
	}
	if pinnedID == "" && ctx != nil {
		if ginCtx, ok := ctx.Value("gin").(*gin.Context); ok && ginCtx != nil {
			pinnedID = strings.TrimSpace(ginCtx.GetHeader(headerAuthID))
		}
	}
	if pinnedID == "" {
		return nil, &coreauth.Error{
			Code:       "pinned_auth_required",
			Message:    "X-PR-Auth-Id is required",
			HTTPStatus: http.StatusBadRequest,
		}
	}
	for _, a := range auths {
		if a != nil && a.ID == pinnedID {
			return a, nil
		}
	}
	return nil, &coreauth.Error{
		Code:       "pinned_auth_not_found",
		Message:    "pinned auth_id not loaded: " + pinnedID,
		HTTPStatus: http.StatusNotFound,
	}
}
