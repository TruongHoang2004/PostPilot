package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/app/credentials"
	"github.com/TruongHoang2004/PostPilot/internal/crypto"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// handleListChannels returns connected publishing channels along with their rate limit usage.
// handleListConnections lists the platform accounts the workspace connected Pages with, with per-account Page health.
func (s *Server) handleListConnections(w http.ResponseWriter, r *http.Request) {
	connections, err := s.store.ListConnections(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "cannot load connections"})
		return
	}
	if connections == nil {
		connections = []domain.ChannelConnection{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"connections": connections})
}

func (s *Server) handleListChannels(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	channels, err := s.store.ListChannels(ctx)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}

	visible := make([]domain.Channel, 0, len(channels))
	for _, channel := range channels {
		if role, ok := s.resolveChannelPermission(ctx, channel.ID); ok && domain.CanViewChannel(role) {
			visible = append(visible, channel)
		}
	}
	channels = visible

	for i := range channels {
		if rawTok, err := s.cipher.Decrypt(channels[i].EncryptedAccessToken); err == nil {
			channels[i].MaskedToken = crypto.MaskToken(rawTok)
		}
		if usage, err := s.redis.GetChannelRateLimit(ctx, channels[i].RateLimitKey()); err == nil && usage.MaxPercent() > 0 {
			channels[i].RateLimitCallCount = usage.CallCount
			channels[i].RateLimitTotalTime = usage.TotalTime
			channels[i].RateLimitTotalCPU = usage.TotalCPUTime
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"channels": channels,
	})
}

// handleUpsertChannel creates or updates a publishing Channel.
func (s *Server) handleUpsertChannel(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Platform    string `json:"platform"`
		ExternalID  string `json:"external_id"`
		Name        string `json:"name"`
		Category    string `json:"category"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json body"})
		return
	}

	platform := domain.NormalizePlatform(domain.PlatformType(strings.ToUpper(strings.TrimSpace(req.Platform))))
	if _, ok := s.registry.Describe(platform); !ok {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": fmt.Sprintf("platform %s is not supported", platform)})
		return
	}
	if platform != domain.PlatformFacebook {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "manual token connection is only available for FACEBOOK"})
		return
	}
	req.ExternalID = strings.TrimSpace(req.ExternalID)
	req.Name = strings.TrimSpace(req.Name)
	req.AccessToken = strings.TrimSpace(req.AccessToken)

	if req.ExternalID == "" || req.Name == "" || req.AccessToken == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": "external_id, name, and access_token are required",
		})
		return
	}

	// For Facebook channels where a User Access Token is provided instead of Page Access Token,
	// automatically invoke the Facebook adapter to extract the correct Page Access Token.
	finalToken := req.AccessToken
	if s.fbClient != nil {
		if managedPages, err := s.fbClient.FetchManagedPages(r.Context(), req.AccessToken); err == nil && len(managedPages) > 0 {
			for _, mp := range managedPages {
				if mp.PageID == req.ExternalID && mp.AccessToken != "" {
					finalToken = mp.AccessToken
					if req.Category == "" && mp.Category != "" {
						req.Category = mp.Category
					}
					break
				}
			}
		}
	}

	if err := s.verifyPageIdentity(r.Context(), finalToken, req.ExternalID); err != nil {
		writeJSON(w, 400, map[string]any{"error": err.Error()})
		return
	}

	// A Page belongs to one workspace only.
	if owner, err := s.store.FindChannelOrganization(r.Context(), platform, req.ExternalID); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "cannot check whether the Page is already connected"})
		return
	} else if owner != "" && owner != domain.TenantFromContext(r.Context()).OrganizationID {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "Fanpage này đã được liên kết với một workspace khác"})
		return
	}

	encryptedToken, err := s.cipher.Encrypt(finalToken)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "encrypt token failed: " + err.Error()})
		return
	}

	channel, err := s.store.UpsertChannel(r.Context(), &domain.Channel{
		Platform:             platform,
		ExternalID:           req.ExternalID,
		Name:                 req.Name,
		Category:             req.Category,
		EncryptedAccessToken: encryptedToken,
		TokenStatus:          domain.TokenStatusActive,
		IsActive:             true,
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}

	channel.MaskedToken = crypto.MaskToken(finalToken)
	writeJSON(w, http.StatusCreated, channel)
}

// handleVerifyChannelToken verifies credential health for a Channel via `domain.PublisherRegistry`.
func (s *Server) handleVerifyChannelToken(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	channelID := r.PathValue("id")

	channel, err := s.store.GetChannelByID(ctx, channelID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "channel not found"})
		return
	}

	if !s.requireChannelRole(w, r, channel.ID, domain.CanManageChannel, "insufficient permissions to verify this channel") {
		return
	}

	rawToken, err := s.creds.AccessToken(ctx, channel)
	var corrupt *credentials.CorruptError
	if errors.As(err, &corrupt) {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "decrypt token failed"})
		return
	}
	if err != nil {
		s.writeCredentialCheck(w, r, channel, nil, err)
		return
	}

	publisher, err := s.registry.Get(channel.Platform)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}

	if channel.HasRefreshToken() {
		if s.checkedLately(ctx, channel) {
			if at := channel.LastCheckedAt; at == nil || time.Since(*at) > verifyEvery {
				s.writeCredentialCheck(w, r, channel, nil, credentials.ErrCredentialUnavailable) // the last question got no answer
				return
			}
			// The platform has called the connection good since then, and a disconnected channel does not get past AccessToken.
			writeJSON(w, http.StatusOK, map[string]any{"channel_id": channel.ID, "token_status": channel.TokenStatus, "is_valid": true, "last_checked_at": channel.LastCheckedAt})
			return
		}
		health, err := s.creds.Verify(ctx, channel, publisher, rawToken)
		s.writeCredentialCheck(w, r, channel, health, err)
		return
	}

	health, err := publisher.VerifyToken(ctx, rawToken)
	now := time.Now().UTC()
	if err != nil || health == nil || !health.IsValid {
		_ = s.store.UpdateChannelTokenStatus(ctx, channel.ID, domain.TokenStatusExpired, now)
		errMsg := "token invalid"
		if err != nil {
			errMsg = "token verification unavailable; check connection and retry"
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"channel_id":   channel.ID,
			"token_status": domain.TokenStatusExpired,
			"is_valid":     false,
			"error":        errMsg,
		})
		return
	}

	_ = s.store.UpdateChannelTokenStatus(ctx, channel.ID, domain.TokenStatusActive, now)
	writeJSON(w, http.StatusOK, map[string]any{
		"channel_id":   channel.ID,
		"token_status": domain.TokenStatusActive,
		"is_valid":     true,
		"debug_info":   health.Info,
	})
}

// credentialLockWait is how long a deletion waits for a refresh of the channel's token that is running.
const credentialLockWait = 15 * time.Second

// verifyEvery is how often a person can have the platform asked about one channel. All workspaces share the calls a
// platform allows PostPilot.
const verifyEvery = 10 * time.Minute

// checkedLately is true when the platform is not to be asked about the channel again yet, also when nobody can say.
func (s *Server) checkedLately(ctx context.Context, channel *domain.Channel) bool {
	first, err := s.redis.First(ctx, verifyTurn(channel), verifyEvery)
	return err != nil || !first
}

func verifyTurn(channel *domain.Channel) string { return "verify:" + channel.ID }

// writeCredentialCheck answers verify-token for a channel with a refresh token. Its status is never written here: only
// a refused refresh token or a change of the account disconnects such a channel, and the credential service records that
// itself.
func (s *Server) writeCredentialCheck(w http.ResponseWriter, r *http.Request, channel *domain.Channel, health *domain.TokenHealthResult, err error) {
	body := map[string]any{"channel_id": channel.ID, "token_status": channel.TokenStatus, "is_valid": err == nil}
	switch {
	case err == nil:
		info := health.Info
		if ends := channel.RefreshTokenExpiresAt; ends != nil {
			info.ExpiresAt = ends.Unix()
		}
		body["debug_info"] = info
		_ = s.store.MarkChannelTokenChecked(r.Context(), channel.ID, time.Now().UTC())
	case errors.Is(err, credentials.ErrChannelDisconnected):
		body["error"] = "token invalid"
		if errors.Is(err, credentials.ErrAccountChanged) {
			body["account_changed"] = true
		}
	case errors.Is(err, credentials.ErrCredentialUnavailable):
		body["error"] = "token verification unavailable; check connection and retry"
	default:
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, body)
}

// handleDeleteChannel removes a channel and purges related cached data.
func (s *Server) handleDeleteChannel(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	channelID := r.PathValue("id")

	if !s.requireChannelRole(w, r, channelID, domain.CanManageChannel, "insufficient permissions to delete channel") {
		return
	}

	channel, err := s.store.GetChannelByID(ctx, channelID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "channel not found"})
		return
	}
	if channel.HasRefreshToken() {
		s.disconnectChannel(w, r, channel)
		return
	}

	if err := s.store.DeleteChannel(ctx, channelID); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "delete channel failed: " + err.Error()})
		return
	}

	if channel.ExternalID != "" {
		_ = s.redis.DeleteChannelRateLimit(ctx, channel.RateLimitKey())
	}

	s.logger.Info("Channel deleted successfully", "channel_id", channelID, "name", channel.Name, "platform", channel.Platform)

	writeJSON(w, http.StatusOK, map[string]any{
		"message":    "Channel deleted successfully",
		"channel_id": channelID,
	})
}

// disconnectChannel removes a channel whose access PostPilot can renew by itself, and takes that access back at the
// platform. Posts that are on their way there are given up only if the person says so: ?abandon=true.
func (s *Server) disconnectChannel(w http.ResponseWriter, r *http.Request, channel *domain.Channel) {
	ctx := r.Context()
	abandon := r.URL.Query().Get("abandon") == "true"
	removed, open, err := s.store.RemoveChannel(ctx, channel.ID, abandon, credentialLockWait)
	switch {
	case errors.Is(err, domain.ErrChannelBusy):
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error() + "; add ?abandon=true to delete the channel all the same", "open_posts": open})
		return
	case errors.Is(err, domain.ErrChannelNotFound):
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "channel not found"})
		return
	case err != nil:
		s.logger.Error("Channel not deleted", "channel_id", channel.ID, "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "the channel could not be deleted; try again"})
		return
	}
	_ = s.redis.DeleteChannelRateLimit(ctx, channel.RateLimitKey())
	// Recorded first: the platform may need more time than this process has left.
	s.logger.Info("Channel deleted", "channel_id", channel.ID, "name", channel.Name, "platform", channel.Platform, "abandoned_posts", open)
	if open > 0 {
		s.audit(ctx, "CHANNEL_DELETE", "CHANNEL", channel.ID, map[string]any{"name": channel.Name, "platform": channel.Platform, "abandoned_posts": open})
	}
	revoked := s.creds.Revoke(ctx, removed) == nil // a failure has its own log line
	writeJSON(w, http.StatusOK, map[string]any{"message": "Channel deleted successfully", "channel_id": channel.ID, "access_revoked": revoked})
}

func (s *Server) verifyPageIdentity(ctx context.Context, token, pageID string) error {
	if s.fbClient == nil {
		return fmt.Errorf("Facebook integration is not configured")
	}
	identity, _, err := s.fbClient.Get(ctx, "me", url.Values{"fields": {"id,name"}, "access_token": {token}})
	if err != nil {
		return fmt.Errorf("cannot verify Facebook Page token; reconnect the Page")
	}
	id, _ := identity["id"].(string)
	if id == "" || id != pageID {
		return fmt.Errorf("access token does not belong to the selected Facebook Page")
	}
	return nil
}
