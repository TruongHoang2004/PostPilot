package api

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/config"
	"github.com/TruongHoang2004/PostPilot/internal/crypto"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// connectTarget is a platform accounts can be connected on: registered, able to connect, and with an app mapping.
type connectTarget struct {
	desc      domain.PlatformDescriptor
	connector domain.ConnectorPort
	app       config.OAuthAppConfig
}

// connectTarget resolves the {platform} segment of a connect route, which is the lower-case platform id.
func (s *Server) connectTarget(segment string) (*connectTarget, bool) {
	desc, ok := s.registry.Describe(domain.PlatformType(strings.ToUpper(segment)))
	// Exact match only: not "FACEBOOK", and not the empty segment, which the registry reads as Facebook.
	if !ok || strings.ToLower(string(desc.Platform)) != segment {
		return nil, false
	}
	adapter, err := s.registry.Get(desc.Platform)
	if err != nil {
		return nil, false
	}
	connector, ok := adapter.(domain.ConnectorPort)
	if !ok {
		return nil, false
	}
	app, ok := s.oauthApp(desc.Platform)
	if !ok {
		return nil, false
	}
	return &connectTarget{desc: desc, connector: connector, app: app}, true
}

// isConnectCallback reports whether path is exactly the OAuth callback of a connectable platform. Those are public:
// the browser comes back from the platform without a bearer, and the handler checks the state and its cookie.
func (s *Server) isConnectCallback(path string) bool {
	segment, ok := strings.CutPrefix(path, "/api/v1/auth/")
	if !ok {
		return false
	}
	if segment, ok = strings.CutSuffix(segment, "/callback"); !ok {
		return false
	}
	_, ok = s.connectTarget(segment)
	return ok
}

// handleConnectLogin starts connecting accounts: it returns the platform's consent URL and binds the attempt to
// this browser, user and workspace.
func (s *Server) handleConnectLogin(w http.ResponseWriter, r *http.Request) {
	target, ok := s.connectTarget(r.PathValue("platform"))
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "unknown platform"})
		return
	}
	if target.app.ClientID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": target.app.ClientIDEnv + " is not configured in .env"})
		return
	}
	front, frontErr := url.Parse(s.cfg.FrontendURL)
	callback, callbackErr := url.Parse(target.app.RedirectURI)
	if frontErr != nil || callbackErr != nil || front.Host == "" || callback.Host != front.Host || callback.Scheme != front.Scheme {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": fmt.Sprintf(
			"%s must use the frontend origin and /api/v1/auth/%s/callback so the browser can bind OAuth securely",
			target.app.RedirectEnv, r.PathValue("platform"))})
		return
	}

	tc := domain.TenantFromContext(r.Context())
	state := crypto.SignOAuthState(crypto.OAuthFlow{
		Purpose: crypto.OAuthConnect, Platform: string(target.desc.Platform), OrgID: tc.OrganizationID, UserID: tc.UserID,
	}, s.cfg.APIAdminKey)
	if err := s.store.CreateOAuthState(r.Context(), oauthStateHash(state), time.Now().Add(10*time.Minute)); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "cannot start secure OAuth session"})
		return
	}
	http.SetCookie(w, &http.Cookie{Name: oauthCookieName(s.cfg.FrontendURL), Value: state, Path: "/", MaxAge: 600, HttpOnly: true, Secure: front.Scheme == "https", SameSite: http.SameSiteLaxMode})
	writeJSON(w, http.StatusOK, map[string]any{"oauth_login_url": target.connector.AuthURL(target.app.OAuthApp, domain.AuthRequest{
		State: state, CodeChallenge: crypto.PKCEChallenge(crypto.PKCEVerifier(state, s.cfg.APIAdminKey)),
	})})
}

// handleConnectCallback is where a platform sends the browser back. The signed state says which flow, platform, user
// and workspace the attempt belongs to; nothing in the query is trusted for that. Facebook sign-in and account
// linking share the callback URL registered with Meta.
func (s *Server) handleConnectCallback(w http.ResponseWriter, r *http.Request) {
	target, ok := s.connectTarget(r.PathValue("platform"))
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "unknown platform"})
		return
	}
	query := r.URL.Query()
	code, state := query.Get("code"), query.Get("state")
	targetHost := s.cfg.FrontendURL
	if targetHost == "" {
		targetHost = "http://localhost:3000"
	}
	fail := func(message string) {
		http.Redirect(w, r, targetHost+"/?oauth=error&message="+url.QueryEscape(message), http.StatusTemporaryRedirect)
	}

	cookie, cookieErr := r.Cookie(oauthCookieName(s.cfg.FrontendURL))
	http.SetCookie(w, &http.Cookie{Name: oauthCookieName(s.cfg.FrontendURL), Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: strings.HasPrefix(s.cfg.FrontendURL, "https://"), SameSite: http.SameSiteLaxMode})
	if cookieErr != nil || state == "" || subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(state)) != 1 {
		http.Error(w, "OAuth browser session mismatch; reconnect from PostPilot", http.StatusForbidden)
		return
	}
	if providerErr := query.Get("error"); providerErr != "" {
		fail(providerErrorMessage(target, providerErr, query.Get("error_description")))
		return
	}
	if code == "" {
		fail("missing oauth code parameter")
		return
	}

	flow, err := crypto.VerifyOAuthState(state, s.cfg.APIAdminKey)
	if err == nil && !validFlow(flow, target.desc.Platform) {
		err = crypto.ErrInvalidOAuthState
	}
	if err != nil {
		fail("invalid or expired oauth state: " + err.Error())
		return
	}
	if flow.Purpose != crypto.OAuthConnect {
		if s.fbClient == nil {
			fail("facebook client is not configured")
			return
		}
		if flow.Purpose == crypto.OAuthLink {
			s.completeFBLink(w, r, code, flow.UserID, targetHost)
		} else {
			s.completeFBSignIn(w, r, code, targetHost)
		}
		return
	}

	ctx := domain.WithTenantContext(r.Context(), &domain.TenantContext{OrganizationID: flow.OrgID, UserID: flow.UserID})
	if err := s.store.ConsumeOAuthState(ctx, oauthStateHash(state)); err != nil {
		http.Error(w, "OAuth session expired or already used", http.StatusForbidden)
		return
	}
	if !s.canStillConnect(ctx, flow.OrgID, flow.UserID) {
		http.Error(w, "OAuth workspace access revoked", http.StatusForbidden)
		return
	}

	grant, err := target.connector.Exchange(ctx, target.app.OAuthApp, code, crypto.PKCEVerifier(state, s.cfg.APIAdminKey))
	if err != nil {
		fail(connectFailureText(target.desc, err))
		return
	}
	saved, taken, err := s.connectAccounts(ctx, target, *grant, flow.OrgID, flow.UserID)
	if err != nil {
		fail(err.Error())
		return
	}
	if len(saved) == 0 && len(taken) > 0 {
		fail(takenMessage(target.desc, taken))
		return
	}

	redirect := fmt.Sprintf("%s/?oauth=success&count=%d", targetHost, len(saved))
	if len(taken) > 0 {
		redirect += "&skipped=" + url.QueryEscape(strings.Join(taken, ", "))
	}
	http.Redirect(w, r, redirect, http.StatusTemporaryRedirect)
}

// validFlow accepts a state only on the platform it was signed for. Sign-in and linking exist for Facebook only.
func validFlow(flow crypto.OAuthFlow, platform domain.PlatformType) bool {
	if flow.Platform != string(platform) {
		return false
	}
	switch flow.Purpose {
	case crypto.OAuthConnect:
		return true
	case crypto.OAuthSignIn, crypto.OAuthLink:
		return platform == domain.PlatformFacebook
	}
	return false
}

// canStillConnect re-checks, when the browser comes back, that the user is active and an owner or admin.
func (s *Server) canStillConnect(ctx context.Context, orgID, userID string) bool {
	user, err := s.store.GetUserByID(ctx, userID)
	if err != nil || user == nil || !user.IsActive {
		return false
	}
	members, err := s.store.ListOrganizationMembers(ctx, orgID)
	if err != nil {
		return false
	}
	for _, m := range members {
		if m.UserID == userID && (m.OrgRole == domain.OrgRoleOwner || m.OrgRole == domain.OrgRoleAdmin) {
			return true
		}
	}
	return false
}

// connectAccounts stores every account the grant covers in the workspace and records which platform account and
// PostPilot user connected it. Accounts already connected to another workspace are skipped and returned by name (an
// account belongs to one workspace only). Its errors are safe to show.
func (s *Server) connectAccounts(ctx context.Context, target *connectTarget, grant domain.ConnectGrant, orgID, userID string) (saved []*domain.Channel, taken []string, err error) {
	if orgID == "" {
		return nil, nil, errors.New("organization is required")
	}
	desc := target.desc
	listing, err := target.connector.ListAccounts(ctx, target.app.OAuthApp, grant)
	if err != nil {
		return nil, nil, errors.New(connectFailureText(desc, err))
	}

	lasting := s.refreshes(desc.Platform)
	if lasting {
		for _, acc := range listing.Accounts {
			if acc.RefreshToken == "" { // it would stop working within hours
				return nil, nil, &domain.ConnectError{Message: desc.DisplayName + " did not grant lasting access; connect again and approve every permission"}
			}
		}
	}

	connectionID := ""
	record := func() error {
		if connectionID != "" || listing.AccountID == "" {
			return nil
		}
		conn, err := s.store.UpsertConnection(ctx, &domain.ChannelConnection{
			Platform: desc.Platform, AccountID: listing.AccountID, AccountName: listing.AccountName, ConnectedByUserID: userID,
		})
		if err != nil {
			return fmt.Errorf("cannot record the %s connection; retry after storage is available", desc.DisplayName)
		}
		connectionID = conn.ID
		return nil
	}
	if !lasting { // otherwise only with the first channel: nobody could delete what an account of another workspace leaves
		if err := record(); err != nil {
			return nil, nil, err
		}
	}

	for _, acc := range listing.Accounts {
		progress := ""
		if len(saved) > 0 || desc.Platform == domain.PlatformFacebook {
			progress = fmt.Sprintf("connected %d %ss; ", len(saved), desc.AccountNoun)
		}
		owner, err := s.store.FindChannelOrganization(ctx, desc.Platform, acc.ExternalID)
		if err != nil {
			return saved, taken, fmt.Errorf("%scannot check %s %s; retry after storage is available", progress, desc.AccountNoun, acc.ExternalID)
		}
		if owner != "" && owner != orgID {
			taken = append(taken, acc.Name)
			continue
		}
		encToken, err := s.cipher.Encrypt(acc.AccessToken)
		if err != nil {
			return saved, taken, fmt.Errorf("%scannot encrypt credential for %s %s", progress, desc.AccountNoun, acc.ExternalID)
		}
		encRefresh := ""
		if acc.RefreshToken != "" {
			if encRefresh, err = s.creds.SealRefreshToken(orgID, desc.Platform, acc.ExternalID, acc.RefreshToken); err != nil {
				return saved, taken, fmt.Errorf("%scannot encrypt credential for %s %s", progress, desc.AccountNoun, acc.ExternalID)
			}
		}
		if err := record(); err != nil {
			return saved, taken, err
		}
		ch, err := s.store.UpsertChannel(ctx, &domain.Channel{
			OrganizationID:        orgID,
			Platform:              desc.Platform,
			ExternalID:            acc.ExternalID,
			Name:                  acc.Name,
			Category:              acc.Category,
			EncryptedAccessToken:  encToken,
			TokenExpiresAt:        optionalTime(acc.ExpiresAt),
			EncryptedRefreshToken: encRefresh,
			RefreshTokenExpiresAt: optionalTime(acc.RefreshExpiresAt),
			TokenStatus:           domain.TokenStatusActive,
			IsActive:              true,
			ConnectionID:          connectionID,
		})
		if err != nil {
			return saved, taken, fmt.Errorf("%scould not save %s %s; retry after storage is available", progress, desc.AccountNoun, acc.ExternalID)
		}
		if encRefresh != "" {
			_ = s.redis.ForgetFirst(ctx, verifyTurn(ch)) // a check of the connection before says nothing about this one
		}
		ch.MaskedToken = crypto.MaskToken(acc.AccessToken)
		saved = append(saved, ch)
	}
	return saved, taken, nil
}

// refreshes reports whether access tokens of the platform expire and are refreshed.
func (s *Server) refreshes(platform domain.PlatformType) bool {
	publisher, err := s.registry.Get(platform)
	if err != nil {
		return false
	}
	_, ok := publisher.(domain.TokenRefresher)
	return ok
}

func optionalTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// connectFailureText shows only text an adapter wrote for users; any other error may quote a URL with secrets.
func connectFailureText(desc domain.PlatformDescriptor, err error) string {
	var safe *domain.ConnectError
	if errors.As(err, &safe) {
		return safe.Message
	}
	return desc.DisplayName + " could not complete the connection; try again"
}

// providerErrorMessage explains an error the platform sent to the callback. Facebook's own description has always
// been shown; for other platforms the text is fixed.
func providerErrorMessage(target *connectTarget, code, description string) string {
	if target.desc.Platform == domain.PlatformFacebook {
		return description
	}
	if explainer, ok := target.connector.(domain.RefusalExplainer); ok {
		return explainer.ExplainRefusal(code)
	}
	if code == "access_denied" {
		return target.desc.DisplayName + " access was not granted"
	}
	return target.desc.DisplayName + " could not complete the connection; try again"
}

// takenMessage explains that accounts already belong to another workspace.
func takenMessage(desc domain.PlatformDescriptor, names []string) string {
	accounts := "tài khoản " + desc.DisplayName
	if desc.Platform == domain.PlatformFacebook {
		accounts = "Fanpage"
	}
	return "Các " + accounts + " sau đã được liên kết với một workspace khác nên không thể kết nối lại: " + strings.Join(names, ", ")
}
