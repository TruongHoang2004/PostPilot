package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/TruongHoang2004/PostPilot/internal/crypto"
	"github.com/TruongHoang2004/PostPilot/internal/database"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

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

	target, ok := s.connectTarget("facebook")
	if !ok {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "facebook client is not configured"})
		return
	}
	tc := domain.TenantFromContext(r.Context())
	grant := domain.ConnectGrant{AccessToken: strings.TrimSpace(body.ShortLivedUserToken)}
	savedChannels, taken, err := s.connectAccounts(r.Context(), target, grant, tc.OrganizationID, tc.UserID)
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

// handleFBSignIn starts "Continue with Facebook". It is public and requests identity scopes only.
func (s *Server) handleFBSignIn(w http.ResponseWriter, r *http.Request) {
	s.startFBIdentityFlow(w, crypto.OAuthSignIn, "") // no user or workspace exists yet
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

// handleFBLink starts linking a Facebook account to the already authenticated user (any workspace role).
func (s *Server) handleFBLink(w http.ResponseWriter, r *http.Request) {
	tc := domain.TenantFromContext(r.Context())
	if tc == nil || tc.UserID == "" {
		writeJSON(w, 401, map[string]any{"error": "authentication required"})
		return
	}
	s.startFBIdentityFlow(w, crypto.OAuthLink, tc.UserID)
}

// startFBIdentityFlow signs a state, binds it to this browser by cookie, and returns the identity-scope dialog URL.
func (s *Server) startFBIdentityFlow(w http.ResponseWriter, purpose, userID string) {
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
	state := crypto.SignOAuthState(crypto.OAuthFlow{
		Purpose: purpose, Platform: string(domain.PlatformFacebook), UserID: userID,
	}, s.cfg.APIAdminKey)
	if state == "" {
		writeJSON(w, 503, map[string]any{"error": "cannot start secure session"})
		return
	}
	http.SetCookie(w, &http.Cookie{Name: oauthCookieName(s.cfg.FrontendURL), Value: state, Path: "/", MaxAge: 600, HttpOnly: true, Secure: front.Scheme == "https", SameSite: http.SameSiteLaxMode})
	writeJSON(w, http.StatusOK, map[string]any{"oauth_login_url": s.fbClient.BuildSignInURL(s.cfg.FBAppID, s.cfg.FBRedirectURI, state)})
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
