package api

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/crypto"
	"github.com/TruongHoang2004/PostPilot/internal/database"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// handleFBOAuthLogin initializes the OAuth2 authorization URL for the Facebook Adapter.
func (s *Server) handleFBOAuthLogin(w http.ResponseWriter, r *http.Request) {
	if s.fbClient == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error": "facebook client is not configured",
		})
		return
	}
	if s.cfg.FBAppID == "" || s.cfg.FBAppID == "your_facebook_app_id" {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": "FB_APP_ID is not configured in .env",
		})
		return
	}

	front, frontErr := url.Parse(s.cfg.FrontendURL)
	callback, callbackErr := url.Parse(s.cfg.FBRedirectURI)
	if frontErr != nil || callbackErr != nil || front.Host == "" || callback.Host != front.Host || callback.Scheme != front.Scheme {
		writeJSON(w, 400, map[string]any{"error": "FB_REDIRECT_URI must use the frontend origin and /api/v1/auth/facebook/callback so the browser can bind OAuth securely"})
		return
	}

	tc := domain.TenantFromContext(r.Context())
	state := crypto.SignOAuthState(tc.OrganizationID, tc.UserID, s.cfg.APIAdminKey)
	if err := s.store.CreateOAuthState(r.Context(), oauthStateHash(state), time.Now().Add(10*time.Minute)); err != nil {
		writeJSON(w, 503, map[string]any{"error": "cannot start secure OAuth session"})
		return
	}
	http.SetCookie(w, &http.Cookie{Name: oauthCookieName(s.cfg.FrontendURL), Value: state, Path: "/", MaxAge: 600, HttpOnly: true, Secure: front.Scheme == "https", SameSite: http.SameSiteLaxMode})
	loginURL := s.fbClient.BuildOAuthLoginURL(s.cfg.FBAppID, s.cfg.FBRedirectURI, state)
	writeJSON(w, http.StatusOK, map[string]any{
		"oauth_login_url": loginURL,
	})
}

// handleFBOAuthCallback processes OAuth2 callback from Meta and maps Fanpages to `domain.Channel`.
func (s *Server) handleFBOAuthCallback(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	code := r.URL.Query().Get("code")
	state := r.URL.Query().Get("state")
	fbErr := r.URL.Query().Get("error")
	fbErrDesc := r.URL.Query().Get("error_description")

	targetHost := s.cfg.FrontendURL
	if targetHost == "" {
		targetHost = "http://localhost:3000"
	}

	cookie, cookieErr := r.Cookie(oauthCookieName(s.cfg.FrontendURL))
	http.SetCookie(w, &http.Cookie{Name: oauthCookieName(s.cfg.FrontendURL), Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: strings.HasPrefix(s.cfg.FrontendURL, "https://"), SameSite: http.SameSiteLaxMode})
	if cookieErr != nil || state == "" || subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(state)) != 1 {
		http.Error(w, "OAuth browser session mismatch; reconnect from PostPilot", 403)
		return
	}

	if s.fbClient == nil {
		http.Redirect(w, r, targetHost+"/?oauth=error&message="+url.QueryEscape("facebook client is not configured"), http.StatusTemporaryRedirect)
		return
	}

	if fbErr != "" {
		http.Redirect(w, r, targetHost+"/?oauth=error&message="+url.QueryEscape(fbErrDesc), http.StatusTemporaryRedirect)
		return
	}
	if code == "" {
		http.Redirect(w, r, targetHost+"/?oauth=error&message="+url.QueryEscape("missing oauth code parameter"), http.StatusTemporaryRedirect)
		return
	}

	if state == "" {
		http.Redirect(w, r, targetHost+"/?oauth=error&message="+url.QueryEscape("missing oauth state parameter"), http.StatusTemporaryRedirect)
		return
	}
	orgID, userID, err := crypto.VerifyOAuthState(state, s.cfg.APIAdminKey)
	if err != nil {
		http.Redirect(w, r, targetHost+"/?oauth=error&message="+url.QueryEscape("invalid or expired oauth state: "+err.Error()), http.StatusTemporaryRedirect)
		return
	}
	if orgID == fbLinkMarker {
		s.completeFBLink(w, r, code, userID, targetHost)
		return
	}
	if orgID == "" && userID == fbSignInMarker {
		s.completeFBSignIn(w, r, code, targetHost)
		return
	}

	ctx = domain.WithTenantContext(ctx, &domain.TenantContext{OrganizationID: orgID, UserID: userID})
	if err := s.store.ConsumeOAuthState(ctx, oauthStateHash(state)); err != nil {
		http.Error(w, "OAuth session expired or already used", 403)
		return
	}

	user, userErr := s.store.GetUserByID(ctx, userID)
	members, memberErr := s.store.ListOrganizationMembers(ctx, orgID)
	allowed := false
	for _, member := range members {
		if member.UserID == userID && (member.OrgRole == domain.OrgRoleOwner || member.OrgRole == domain.OrgRoleAdmin) {
			allowed = true
		}
	}
	if userErr != nil || user == nil || !user.IsActive || memberErr != nil || !allowed {
		http.Error(w, "OAuth workspace access revoked", http.StatusForbidden)
		return
	}
	ctx = domain.WithTenantContext(ctx, &domain.TenantContext{UserID: userID, OrganizationID: orgID})

	shortUserToken, err := s.fbClient.ExchangeCodeForUserToken(
		ctx, s.cfg.FBAppID, s.cfg.FBAppSecret, s.cfg.FBRedirectURI, code,
	)
	if err != nil {
		http.Redirect(w, r, targetHost+"/?oauth=error&message="+url.QueryEscape("Facebook token exchange failed; verify app configuration and reconnect"), http.StatusTemporaryRedirect)
		return
	}

	savedChannels, taken, err := s.exchangeAndSaveFacebookChannels(ctx, shortUserToken, orgID, userID)
	if err != nil {
		http.Redirect(w, r, targetHost+"/?oauth=error&message="+url.QueryEscape(err.Error()), http.StatusTemporaryRedirect)
		return
	}
	if len(savedChannels) == 0 && len(taken) > 0 {
		http.Redirect(w, r, targetHost+"/?oauth=error&message="+url.QueryEscape(takenMessage(taken)), http.StatusTemporaryRedirect)
		return
	}

	redirect := fmt.Sprintf("%s/?oauth=success&count=%d", targetHost, len(savedChannels))
	if len(taken) > 0 {
		redirect += "&skipped=" + url.QueryEscape(strings.Join(taken, ", "))
	}
	http.Redirect(w, r, redirect, http.StatusTemporaryRedirect)
}

// handleFBExchangeUserToken receives `short_lived_user_token` and exchanges it for Permanent Page Access Tokens,
// mapping managed pages into `domain.Channel` with `Platform = FACEBOOK`.
func (s *Server) handleFBExchangeUserToken(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ShortLivedUserToken string `json:"short_lived_user_token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.ShortLivedUserToken) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "short_lived_user_token is required"})
		return
	}

	tc := domain.TenantFromContext(r.Context())
	savedChannels, taken, err := s.exchangeAndSaveFacebookChannels(r.Context(), strings.TrimSpace(body.ShortLivedUserToken), tc.OrganizationID, tc.UserID)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"message":        "Permanent Channel Access Tokens synchronized and encrypted successfully",
		"imported_count": len(savedChannels),
		"channels":       savedChannels,
		"skipped_pages":  taken,
	})
}

// takenMessage explains that Pages already belong to another workspace.
func takenMessage(names []string) string {
	return "Các Fanpage sau đã được liên kết với một workspace khác nên không thể kết nối lại: " + strings.Join(names, ", ")
}

// exchangeAndSaveFacebookChannels connects every Page the Facebook user manages to the workspace and records
// which Facebook account and PostPilot user did it. Pages already connected to another workspace are skipped
// and returned by name (a Page belongs to one workspace only).
func (s *Server) exchangeAndSaveFacebookChannels(ctx context.Context, shortUserToken, orgID, connectedByUserID string) (saved []*domain.Channel, taken []string, err error) {
	if s.fbClient == nil {
		return nil, nil, errors.New("facebook client is not configured")
	}
	if orgID == "" {
		return nil, nil, errors.New("organization is required")
	}
	longUserToken := shortUserToken

	if s.cfg.FBAppID != "" && s.cfg.FBAppSecret != "" && s.cfg.FBAppID != "your_facebook_app_id" {
		exchanged, err := s.fbClient.ExchangeShortToLongLivedUserToken(ctx, s.cfg.FBAppID, s.cfg.FBAppSecret, shortUserToken)
		if err != nil {
			return nil, nil, errors.New("Facebook token exchange failed; verify the app configuration and reconnect")
		}
		longUserToken = exchanged
	}

	// Best effort: a failure here must not block connecting the Pages (they then keep any earlier connection).
	connectionID := ""
	if accountID, accountName, accErr := s.fbClient.FetchAccount(ctx, longUserToken); accErr == nil && accountID != "" {
		conn, err := s.store.UpsertConnection(ctx, &domain.ChannelConnection{
			Platform: domain.PlatformFacebook, AccountID: accountID, AccountName: accountName, ConnectedByUserID: connectedByUserID,
		})
		if err != nil {
			return nil, nil, errors.New("cannot record the Facebook connection; retry after storage is available")
		}
		connectionID = conn.ID
	}

	managedPages, err := s.fbClient.FetchManagedPages(ctx, longUserToken)
	if err != nil {
		return nil, nil, errors.New("cannot load Facebook Pages; reconnect and verify Page permissions")
	}

	for _, mp := range managedPages {
		owner, err := s.store.FindChannelOrganization(ctx, domain.PlatformFacebook, mp.PageID)
		if err != nil {
			return saved, taken, fmt.Errorf("connected %d Pages; cannot check Page %s; retry after storage is available", len(saved), mp.PageID)
		}
		if owner != "" && owner != orgID {
			taken = append(taken, mp.PageName)
			continue
		}
		encToken, err := s.cipher.Encrypt(mp.AccessToken)
		if err != nil {
			return saved, taken, fmt.Errorf("connected %d Pages; cannot encrypt credential for Page %s", len(saved), mp.PageID)
		}
		ch, err := s.store.UpsertChannel(ctx, &domain.Channel{
			OrganizationID:       orgID,
			Platform:             domain.PlatformFacebook,
			ExternalID:           mp.PageID,
			Name:                 mp.PageName,
			Category:             mp.Category,
			EncryptedAccessToken: encToken,
			TokenStatus:          domain.TokenStatusActive,
			IsActive:             true,
			ConnectionID:         connectionID,
		})
		if err != nil {
			return saved, taken, fmt.Errorf("connected %d Pages; could not save Page %s; retry after storage is available", len(saved), mp.PageID)
		}
		ch.MaskedToken = crypto.MaskToken(mp.AccessToken)
		saved = append(saved, ch)
	}
	return saved, taken, nil
}

// handleFBWebhookVerify verifies Meta Webhook challenge (`hub.challenge`).
func (s *Server) handleFBWebhookVerify(w http.ResponseWriter, r *http.Request) {
	mode := r.URL.Query().Get("hub.mode")
	token := r.URL.Query().Get("hub.verify_token")
	challenge := r.URL.Query().Get("hub.challenge")

	if mode == "subscribe" && token == s.cfg.FBWebhookVerifyToken {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(challenge))
		return
	}
	w.WriteHeader(http.StatusForbidden)
}

// handleFBWebhookEvent receives webhook event payloads from Meta.
func (s *Server) handleFBWebhookEvent(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusNotImplemented, map[string]any{"error": "webhook event processing is not available; scheduled publishing uses the worker"})
}

func oauthStateHash(state string) string {
	sum := sha256.Sum256([]byte(state))
	return hex.EncodeToString(sum[:])
}

func oauthCookieName(frontendURL string) string {
	if strings.HasPrefix(frontendURL, "https://") {
		return "__Host-postpilot-oauth-state"
	}
	return "postpilot_oauth_state"
}

// fbSignInMarker tags a signed OAuth state as an account sign-in (no user or workspace exists yet).
const fbSignInMarker = "signin:facebook"

// handleFBSignIn starts "Continue with Facebook". It is public and requests identity scopes only.
func (s *Server) handleFBSignIn(w http.ResponseWriter, r *http.Request) {
	s.startFBIdentityFlow(w, fbSignInMarker, "")
}

// completeFBSignIn finishes a sign-in callback. The browser-bound cookie and signed state were already verified.
// An existing identity signs in; otherwise a user and workspace are created. A Facebook email that matches an
// existing password account is never auto-merged, to prevent account takeover.
func (s *Server) completeFBSignIn(w http.ResponseWriter, r *http.Request, code, targetHost string) {
	ctx := r.Context()
	fail := func(msg string) {
		http.Redirect(w, r, targetHost+"/?oauth=error&message="+url.QueryEscape(msg), http.StatusTemporaryRedirect)
	}
	if code == "" {
		fail("missing oauth code parameter")
		return
	}
	userToken, err := s.fbClient.ExchangeCodeForUserToken(ctx, s.cfg.FBAppID, s.cfg.FBAppSecret, s.cfg.FBRedirectURI, code)
	if err != nil {
		fail("Facebook token exchange failed; please try again")
		return
	}
	profile, err := s.fbClient.FetchUserProfile(ctx, userToken)
	if err != nil {
		fail("cannot read your Facebook profile; please try again")
		return
	}

	user, _ := s.store.GetUserByIdentity(ctx, "facebook", profile.ID)
	if user == nil {
		email := strings.ToLower(strings.TrimSpace(profile.Email))
		if email == "" {
			email = "fb_" + profile.ID + "@facebook.invalid"
		}
		if existing, _ := s.store.GetUserByEmail(ctx, email); existing != nil {
			fail("An account with this email already exists. Sign in with your password instead.")
			return
		}
		name := strings.TrimSpace(profile.Name)
		orgName := "My Workspace"
		if name != "" {
			orgName = name + "'s Team"
		}
		user, _, err = s.store.RegisterAccountWithIdentity(ctx, &domain.User{Email: email, FullName: name, IsActive: true}, orgName, "facebook", profile.ID)
		if err != nil {
			fail("cannot provision account; please retry")
			return
		}
	}
	if !user.IsActive {
		fail("account is disabled")
		return
	}
	token, orgs, _, msg := s.issueSession(ctx, user)
	if msg != "" {
		fail(msg)
		return
	}
	// Token goes in the URL fragment so it is never sent to servers or logged in access logs.
	http.Redirect(w, r, targetHost+"/#fb_token="+url.QueryEscape(token)+"&org="+url.QueryEscape(orgs[0].ID), http.StatusTemporaryRedirect)
}

// fbLinkMarker tags a signed OAuth state as "link Facebook to the signed-in user"; the state's user is the linker.
const fbLinkMarker = "link:facebook"

// handleFBLink starts linking a Facebook account to the already authenticated user (any workspace role).
func (s *Server) handleFBLink(w http.ResponseWriter, r *http.Request) {
	tc := domain.TenantFromContext(r.Context())
	if tc == nil || tc.UserID == "" {
		writeJSON(w, 401, map[string]any{"error": "authentication required"})
		return
	}
	s.startFBIdentityFlow(w, fbLinkMarker, tc.UserID)
}

// startFBIdentityFlow signs a state, binds it to this browser by cookie, and returns the identity-scope dialog URL.
func (s *Server) startFBIdentityFlow(w http.ResponseWriter, marker, userID string) {
	if s.fbClient == nil || s.cfg.FBAppID == "" || s.cfg.FBAppID == "your_facebook_app_id" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "facebook sign-in is not configured"})
		return
	}
	front, frontErr := url.Parse(s.cfg.FrontendURL)
	callback, callbackErr := url.Parse(s.cfg.FBRedirectURI)
	if frontErr != nil || callbackErr != nil || front.Host == "" || callback.Host != front.Host || callback.Scheme != front.Scheme {
		writeJSON(w, 400, map[string]any{"error": "FB_REDIRECT_URI must use the frontend origin and /api/v1/auth/facebook/callback so the browser can bind OAuth securely"})
		return
	}
	var state string
	if marker == fbSignInMarker {
		state = crypto.SignOAuthState("", fbSignInMarker, s.cfg.APIAdminKey)
	} else {
		state = crypto.SignOAuthState(marker, userID, s.cfg.APIAdminKey)
	}
	if state == "" {
		writeJSON(w, 503, map[string]any{"error": "cannot start secure session"})
		return
	}
	http.SetCookie(w, &http.Cookie{Name: oauthCookieName(s.cfg.FrontendURL), Value: state, Path: "/", MaxAge: 600, HttpOnly: true, Secure: front.Scheme == "https", SameSite: http.SameSiteLaxMode})
	writeJSON(w, http.StatusOK, map[string]any{"oauth_login_url": s.fbClient.BuildSignInURL(s.cfg.FBAppID, s.cfg.FBRedirectURI, state, s.cfg.FBLoginConfigID)})
}

// completeFBLink attaches the Facebook account to the user who started the flow. The user is taken from the
// signed state and the browser-bound cookie (already verified), so no password or JWT is needed on the callback.
func (s *Server) completeFBLink(w http.ResponseWriter, r *http.Request, code, userID, targetHost string) {
	ctx := r.Context()
	fail := func(msg string) {
		http.Redirect(w, r, targetHost+"/?oauth=error&message="+url.QueryEscape(msg), http.StatusTemporaryRedirect)
	}
	user, err := s.store.GetUserByID(ctx, userID)
	if err != nil || user == nil || !user.IsActive {
		fail("account unavailable")
		return
	}
	if code == "" {
		fail("missing oauth code parameter")
		return
	}
	userToken, err := s.fbClient.ExchangeCodeForUserToken(ctx, s.cfg.FBAppID, s.cfg.FBAppSecret, s.cfg.FBRedirectURI, code)
	if err != nil {
		fail("Facebook token exchange failed; please try again")
		return
	}
	profile, err := s.fbClient.FetchUserProfile(ctx, userToken)
	if err != nil {
		fail("cannot read your Facebook profile; please try again")
		return
	}
	if err := s.store.LinkIdentity(ctx, userID, "facebook", profile.ID); err != nil {
		if errors.Is(err, database.ErrIdentityTaken) {
			fail("This Facebook account is already linked to another PostPilot account, or you already linked a different one.")
			return
		}
		fail("cannot link Facebook; please retry")
		return
	}
	http.Redirect(w, r, targetHost+"/?oauth=linked", http.StatusTemporaryRedirect)
}

// handleFBUnlink removes the Facebook sign-in from the current user. It refuses when the account has no
// password, because unlinking would leave no way to sign in.
func (s *Server) handleFBUnlink(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tc := domain.TenantFromContext(ctx)
	if tc == nil || tc.UserID == "" {
		writeJSON(w, 401, map[string]any{"error": "authentication required"})
		return
	}
	user, err := s.store.GetUserByID(ctx, tc.UserID)
	if err != nil || user == nil {
		writeJSON(w, 401, map[string]any{"error": "account unavailable"})
		return
	}
	if user.PasswordHash == "" {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "set a password before unlinking Facebook, or you could not sign in again"})
		return
	}
	if err := s.store.UnlinkIdentity(ctx, user.ID, "facebook"); err != nil {
		writeJSON(w, 503, map[string]any{"error": "cannot unlink Facebook; please retry"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"facebook_linked": false})
}
