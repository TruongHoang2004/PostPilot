package api

import (
	"context"
	"net/http"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// Authorisation lives here. Organization-wide rules wrap a route at registration (server.go); rules that
// depend on a channel call requireChannelRole once the handler knows which channel is affected.

// orgAdmin admits only organization owners and admins.
func (s *Server) orgAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !domain.TenantFromContext(r.Context()).IsOrgAdminOrOwner() {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "forbidden: only organization owner or admin can do this"})
			return
		}
		next(w, r)
	}
}

// author admits anyone who may create posts on at least one channel.
func (s *Server) author(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		if !domain.TenantFromContext(ctx).IsOrgAdminOrOwner() {
			channels, err := s.store.ListChannels(ctx)
			if err != nil {
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "unable to verify permissions"})
				return
			}
			allowed := false
			for _, ch := range channels {
				if s.hasChannelRole(ctx, ch.ID, domain.CanCreatePost) {
					allowed = true
					break
				}
			}
			if !allowed {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "forbidden: your role cannot create content"})
				return
			}
		}
		next(w, r)
	}
}

// hasChannelRole reports whether the caller's effective role on the channel satisfies the rule.
// Owners and admins resolve to MANAGER, which satisfies every rule.
func (s *Server) hasChannelRole(ctx context.Context, channelID string, rule func(domain.GroupRole) bool) bool {
	role, ok := s.resolveChannelPermission(ctx, channelID)
	return ok && rule(role)
}

// requireChannelRole writes 403 with the message and returns false when the rule is not satisfied.
func (s *Server) requireChannelRole(w http.ResponseWriter, r *http.Request, channelID string, rule func(domain.GroupRole) bool, message string) bool {
	if s.hasChannelRole(r.Context(), channelID, rule) {
		return true
	}
	writeJSON(w, http.StatusForbidden, map[string]any{"error": message})
	return false
}
