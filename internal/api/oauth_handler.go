package api

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/crypto"
	"github.com/TruongHoang2004/PostPilot/internal/database"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// OAuth 2.1 authorization server for the remote MCP connector (see docs/MCP_SERVER.md).
// Public clients only, PKCE S256 only,
// redirect URIs restricted to Claude's callbacks and loopback, opaque tokens stored as hashes.

const (
	oauthCodeTTL        = 5 * time.Minute
	oauthAccessTTL      = time.Hour
	oauthRefreshTTL     = 30 * 24 * time.Hour
	oauthTicketTTL      = 5 * time.Minute
	oauthScope          = "postpilot"
	oauthMaxClientIDLen = 2048
	loginFailLimit      = 10
	loginFailWindow     = 15 * time.Minute
	loginFailMaxKeys    = 10000
)

// claudeRedirectURIs are the exact hosted callbacks Claude (web, Desktop, mobile) uses.
var claudeRedirectURIs = map[string]bool{
	"https://claude.ai/api/mcp/auth_callback":  true,
	"https://claude.com/api/mcp/auth_callback": true,
}

// allowedRedirectURI accepts Claude's hosted callbacks and loopback callbacks on any port
// (Claude Code). Codes can therefore never be delivered to an arbitrary third-party site.
func allowedRedirectURI(raw string) bool {
	if claudeRedirectURIs[raw] {
		return true
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	host := u.Hostname()
	return (host == "localhost" || host == "127.0.0.1") && u.Path == "/callback"
}

// connector holds the OAuth/MCP connector state for one API server.
type connector struct {
	s        *Server
	issuer   string // e.g. https://api-postpilot.hexta.org
	resource string // issuer + "/mcp"
	api      http.Handler
	failures *failureLimiter
	tmpl     *template.Template
}

func newConnector(s *Server, api http.Handler) *connector {
	return &connector{
		s:        s,
		issuer:   s.cfg.PublicAPIURL,
		resource: s.cfg.PublicAPIURL + "/mcp",
		api:      api,
		failures: newFailureLimiter(loginFailLimit, loginFailWindow),
		tmpl:     template.Must(template.New("oauth").Parse(oauthPageHTML)),
	}
}

// routes returns the connector handler, or nil for paths it does not own.
func (c *connector) route(r *http.Request) http.HandlerFunc {
	switch r.URL.Path {
	case "/mcp", "/mcp/":
		return c.handleMCP
	case "/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp":
		return c.onlyGET(c.handleResourceMetadata)
	case "/.well-known/oauth-authorization-server":
		return c.onlyGET(c.handleServerMetadata)
	case "/oauth/register":
		return c.onlyPOST(c.handleRegister)
	case "/oauth/authorize":
		return c.handleAuthorize
	case "/oauth/token":
		return c.onlyPOST(c.handleToken)
	case ticketUploadPath:
		return c.s.handleTicketUpload // authenticated by the ticket, not by a session
	}
	return nil
}

func (c *connector) onlyGET(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET")
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
			return
		}
		h(w, r)
	}
}

func (c *connector) onlyPOST(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
			return
		}
		h(w, r)
	}
}

func (c *connector) resourceMetadataURL() string {
	return c.issuer + "/.well-known/oauth-protected-resource/mcp"
}

func (c *connector) handleResourceMetadata(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"resource":                 c.resource,
		"authorization_servers":    []string{c.issuer},
		"bearer_methods_supported": []string{"header"},
		"scopes_supported":         []string{oauthScope},
		"resource_name":            "PostPilot",
	})
}

func (c *connector) handleServerMetadata(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                         c.issuer,
		"authorization_endpoint":                         c.issuer + "/oauth/authorize",
		"token_endpoint":                                 c.issuer + "/oauth/token",
		"registration_endpoint":                          c.issuer + "/oauth/register",
		"response_types_supported":                       []string{"code"},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":               []string{"S256"},
		"token_endpoint_auth_methods_supported":          []string{"none"},
		"scopes_supported":                               []string{oauthScope},
		"authorization_response_iss_parameter_supported": true,
	})
}

func oauthError(w http.ResponseWriter, status int, code, desc string) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, status, map[string]any{"error": code, "error_description": desc})
}

// handleRegister implements RFC 7591 dynamic client registration for public clients.
func (c *connector) handleRegister(w http.ResponseWriter, r *http.Request) {
	var req struct {
		RedirectURIs []string `json:"redirect_uris"`
		ClientName   string   `json:"client_name"`
		GrantTypes   []string `json:"grant_types"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "invalid JSON body")
		return
	}
	if len(req.RedirectURIs) == 0 || len(req.RedirectURIs) > 5 {
		oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", "between 1 and 5 redirect_uris are required")
		return
	}
	for _, u := range req.RedirectURIs {
		if len(u) > 200 || !allowedRedirectURI(u) {
			oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", "redirect_uri not allowed: only Claude callbacks and loopback http://localhost:<port>/callback are accepted")
			return
		}
	}
	for _, g := range req.GrantTypes {
		if g != "authorization_code" && g != "refresh_token" {
			oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "unsupported grant type "+g)
			return
		}
	}
	name := strings.TrimSpace(req.ClientName)
	if len([]rune(name)) > 100 {
		name = string([]rune(name)[:100])
	}
	client := &domain.OAuthClient{ClientName: name, RedirectURIs: req.RedirectURIs, IssuedAt: time.Now().Unix(), Nonce: randomToken(8)}
	client.ID = c.signClient(client)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, map[string]any{
		"client_id":                  client.ID,
		"client_id_issued_at":        client.IssuedAt,
		"client_name":                client.ClientName,
		"redirect_uris":              client.RedirectURIs,
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	})
}

// Client ids are stateless: "ppc_" + base64url(JSON metadata) + "." + base64url(HMAC). Registration
// therefore stores nothing, so anonymous registrations cannot fill the database or exhaust a quota.
func (c *connector) clientKey() []byte {
	k := hmac.New(sha256.New, []byte(c.s.cfg.APIAdminKey))
	k.Write([]byte("postpilot-oauth-client-v1"))
	return k.Sum(nil)
}

func (c *connector) signClient(cl *domain.OAuthClient) string {
	payload, _ := json.Marshal(cl)
	body := base64.RawURLEncoding.EncodeToString(payload)
	m := hmac.New(sha256.New, c.clientKey())
	m.Write([]byte(body))
	return "ppc_" + body + "." + base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// parseClient verifies a client id and returns its registration metadata.
func (c *connector) parseClient(id string) (*domain.OAuthClient, error) {
	errBad := errors.New("unknown client")
	if len(id) > oauthMaxClientIDLen || !strings.HasPrefix(id, "ppc_") {
		return nil, errBad
	}
	body, sig, ok := strings.Cut(strings.TrimPrefix(id, "ppc_"), ".")
	if !ok {
		return nil, errBad
	}
	m := hmac.New(sha256.New, c.clientKey())
	m.Write([]byte(body))
	want := base64.RawURLEncoding.EncodeToString(m.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(want), []byte(sig)) != 1 {
		return nil, errBad
	}
	payload, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return nil, errBad
	}
	var cl domain.OAuthClient
	if err := json.Unmarshal(payload, &cl); err != nil || len(cl.RedirectURIs) == 0 {
		return nil, errBad
	}
	cl.ID = id
	return &cl, nil
}

// oauthAuthRequest is the validated set of /oauth/authorize parameters.
type oauthAuthRequest struct {
	ClientID, RedirectURI, State, Challenge, Resource, Scope string
	ClientName                                               string
}

// parseAuthorize validates the request. A non-empty pageErr means the client or redirect URI is
// unusable: show an error page and never redirect. Otherwise a non-empty redirectErr is an OAuth
// error to send back to the (validated) redirect URI.
func (c *connector) parseAuthorize(ctx context.Context, v url.Values) (ar oauthAuthRequest, pageErr, redirectErr, redirectDesc string) {
	ar = oauthAuthRequest{ClientID: v.Get("client_id"), RedirectURI: v.Get("redirect_uri"), State: v.Get("state"),
		Challenge: v.Get("code_challenge"), Resource: v.Get("resource"), Scope: v.Get("scope")}
	client, err := c.parseClient(ar.ClientID)
	if err != nil {
		return ar, "Ứng dụng này chưa được đăng ký với PostPilot (unknown client_id).", "", ""
	}
	registered := false
	for _, u := range client.RedirectURIs {
		if u == ar.RedirectURI {
			registered = true
		}
	}
	if !registered || !allowedRedirectURI(ar.RedirectURI) {
		return ar, "Địa chỉ quay lại (redirect_uri) không hợp lệ cho ứng dụng này.", "", ""
	}
	ar.ClientName = client.ClientName
	switch {
	case v.Get("response_type") != "code":
		return ar, "", "unsupported_response_type", "response_type must be code"
	case v.Get("code_challenge_method") != "S256" || len(ar.Challenge) < 43 || len(ar.Challenge) > 128:
		return ar, "", "invalid_request", "PKCE with code_challenge_method=S256 is required"
	case ar.Resource != "" && ar.Resource != c.resource:
		return ar, "", "invalid_target", "unknown resource"
	}
	ar.Resource = c.resource
	return ar, "", "", ""
}

func (c *connector) redirectWithError(w http.ResponseWriter, r *http.Request, ar oauthAuthRequest, code, desc string) {
	q := url.Values{"error": {code}, "error_description": {desc}, "iss": {c.issuer}}
	if ar.State != "" {
		q.Set("state", ar.State)
	}
	http.Redirect(w, r, ar.RedirectURI+"?"+q.Encode(), http.StatusFound)
}

type pageData struct {
	Issuer, Front, Error, Notice, AppName, RedirectHost, Email, Ticket string
	Params                                                             map[string]string
	Orgs                                                               []domain.Organization
	ChooseOrg                                                          bool
}

func (c *connector) renderPage(w http.ResponseWriter, status int, d pageData) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	// Browsers apply form-action to the redirect that follows the form POST, so the validated
	// redirect origin must be allowed too.
	formAction := "'self'"
	if u, err := url.Parse(d.Params["redirect_uri"]); err == nil && u.Scheme != "" && u.Host != "" {
		formAction += " " + u.Scheme + "://" + u.Host
	}
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action "+formAction+"; frame-ancestors 'none'; base-uri 'none'")
	w.WriteHeader(status)
	d.Issuer, d.Front = c.issuer, c.s.cfg.FrontendURL
	if err := c.tmpl.Execute(w, d); err != nil {
		c.s.logger.Error("render oauth page failed", "error", err)
	}
}

func (ar oauthAuthRequest) params() map[string]string {
	return map[string]string{
		"client_id": ar.ClientID, "redirect_uri": ar.RedirectURI, "state": ar.State,
		"code_challenge": ar.Challenge, "code_challenge_method": "S256", "response_type": "code",
		"resource": ar.Resource, "scope": ar.Scope,
	}
}

func (ar oauthAuthRequest) appName() string {
	if ar.ClientName != "" {
		return ar.ClientName
	}
	return "Ứng dụng AI"
}

func redirectHost(raw string) string {
	if u, err := url.Parse(raw); err == nil {
		return u.Host
	}
	return raw
}

// handleAuthorize shows the sign-in page (GET) and processes it (POST).
func (c *connector) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, POST")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	var values url.Values
	if r.Method == http.MethodPost {
		r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
		if err := r.ParseForm(); err != nil {
			c.renderPage(w, http.StatusBadRequest, pageData{Error: "Yêu cầu không hợp lệ."})
			return
		}
		values = r.PostForm
	} else {
		values = r.URL.Query()
	}
	ctx := r.Context()
	ar, pageErr, redirErr, redirDesc := c.parseAuthorize(ctx, values)
	if pageErr != "" {
		c.renderPage(w, http.StatusBadRequest, pageData{Error: pageErr})
		return
	}
	if redirErr != "" {
		c.redirectWithError(w, r, ar, redirErr, redirDesc)
		return
	}
	base := pageData{AppName: ar.appName(), RedirectHost: redirectHost(ar.RedirectURI), Params: ar.params()}
	if r.Method == http.MethodGet {
		c.renderPage(w, http.StatusOK, base)
		return
	}
	if values.Get("action") == "cancel" {
		c.redirectWithError(w, r, ar, "access_denied", "the user denied access")
		return
	}

	// Step 2: organization chosen with a ticket from step 1.
	if ticket := values.Get("ticket"); ticket != "" {
		userID, ok := c.verifyTicket(ticket, ar)
		if !ok {
			base.Error = "Phiên đăng nhập đã hết hạn, vui lòng đăng nhập lại."
			c.renderPage(w, http.StatusBadRequest, base)
			return
		}
		user, err := c.s.store.GetUserByID(ctx, userID)
		if err != nil || user == nil || !user.IsActive {
			base.Error = "Tài khoản không khả dụng."
			c.renderPage(w, http.StatusForbidden, base)
			return
		}
		orgs, err := c.s.store.ListUserOrganizations(ctx, userID)
		if err != nil {
			base.Error = "Không tải được danh sách workspace, vui lòng thử lại."
			c.renderPage(w, http.StatusServiceUnavailable, base)
			return
		}
		orgID := values.Get("org_id")
		for _, o := range orgs {
			if o.ID == orgID {
				c.issueCode(w, r, ar, userID, orgID)
				return
			}
		}
		base.Error = "Vui lòng chọn một workspace."
		base.ChooseOrg, base.Orgs, base.Ticket, base.Email = true, orgs, ticket, user.Email
		c.renderPage(w, http.StatusBadRequest, base)
		return
	}

	// Step 1: email + password.
	email := strings.ToLower(strings.TrimSpace(values.Get("email")))
	base.Email = email
	if email == "" || values.Get("password") == "" {
		base.Error = "Vui lòng nhập email và mật khẩu."
		c.renderPage(w, http.StatusBadRequest, base)
		return
	}
	if !c.failures.allowed(email) {
		base.Error = "Đăng nhập sai quá nhiều lần. Vui lòng thử lại sau 15 phút."
		c.renderPage(w, http.StatusTooManyRequests, base)
		return
	}
	user, err := c.s.store.GetUserByEmail(ctx, email)
	hash := dummyPasswordHash // same hashing cost for unknown emails, so timing does not reveal accounts
	if err == nil && user != nil {
		hash = user.PasswordHash
	}
	passwordOK := crypto.VerifyPassword(values.Get("password"), hash)
	if err != nil || user == nil || !user.IsActive || !passwordOK {
		c.failures.fail(email)
		base.Error = "Email hoặc mật khẩu không đúng."
		c.renderPage(w, http.StatusUnauthorized, base)
		return
	}
	c.failures.reset(email)
	orgs, err := c.s.store.ListUserOrganizations(ctx, user.ID)
	if err != nil {
		base.Error = "Không tải được danh sách workspace, vui lòng thử lại."
		c.renderPage(w, http.StatusServiceUnavailable, base)
		return
	}
	switch len(orgs) {
	case 0:
		base.Error = "Tài khoản chưa thuộc workspace nào."
		c.renderPage(w, http.StatusForbidden, base)
	case 1:
		c.issueCode(w, r, ar, user.ID, orgs[0].ID)
	default:
		base.ChooseOrg, base.Orgs, base.Ticket = true, orgs, c.signTicket(user.ID, ar)
		c.renderPage(w, http.StatusOK, base)
	}
}

func (c *connector) issueCode(w http.ResponseWriter, r *http.Request, ar oauthAuthRequest, userID, orgID string) {
	code := randomToken(32)
	err := c.s.store.CreateOAuthCode(r.Context(), &domain.OAuthCode{
		Hash: hashToken(code), ClientID: ar.ClientID, UserID: userID, OrganizationID: orgID,
		RedirectURI: ar.RedirectURI, CodeChallenge: ar.Challenge, Resource: ar.Resource,
		ExpiresAt: time.Now().Add(oauthCodeTTL),
	})
	if err != nil {
		c.s.logger.Error("oauth code issue failed", "error", err)
		c.renderPage(w, http.StatusServiceUnavailable, pageData{Error: "Không thể hoàn tất đăng nhập, vui lòng thử lại."})
		return
	}
	c.s.logger.Info("oauth authorization granted", "client_id", ar.ClientID, "user_id", userID, "organization_id", orgID)
	q := url.Values{"code": {code}, "iss": {c.issuer}}
	if ar.State != "" {
		q.Set("state", ar.State)
	}
	http.Redirect(w, r, ar.RedirectURI+"?"+q.Encode(), http.StatusFound)
}

// Tickets carry a signed-in user between the password step and the workspace step. They are bound
// to the authorization request so they cannot be replayed for another client or PKCE challenge.
func (c *connector) ticketKey() []byte {
	k := hmac.New(sha256.New, []byte(c.s.cfg.APIAdminKey))
	k.Write([]byte("postpilot-oauth-ticket-v1"))
	return k.Sum(nil)
}

func (c *connector) ticketMAC(userID string, exp int64, ar oauthAuthRequest) string {
	m := hmac.New(sha256.New, c.ticketKey())
	m.Write([]byte(userID + "\x00" + strconv.FormatInt(exp, 10) + "\x00" + ar.ClientID + "\x00" + ar.RedirectURI + "\x00" + ar.Challenge))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (c *connector) signTicket(userID string, ar oauthAuthRequest) string {
	exp := time.Now().Add(oauthTicketTTL).Unix()
	return userID + "." + strconv.FormatInt(exp, 10) + "." + c.ticketMAC(userID, exp, ar)
}

func (c *connector) verifyTicket(ticket string, ar oauthAuthRequest) (string, bool) {
	parts := strings.Split(ticket, ".")
	if len(parts) != 3 {
		return "", false
	}
	exp, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || time.Now().Unix() > exp {
		return "", false
	}
	want := c.ticketMAC(parts[0], exp, ar)
	if subtle.ConstantTimeCompare([]byte(want), []byte(parts[2])) != 1 {
		return "", false
	}
	return parts[0], true
}

// handleToken implements the authorization_code (with PKCE) and refresh_token grants.
func (c *connector) handleToken(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "form-encoded body required")
		return
	}
	f := r.PostForm
	ctx := r.Context()
	clientID := f.Get("client_id")
	if clientID == "" {
		oauthError(w, http.StatusUnauthorized, "invalid_client", "client_id is required")
		return
	}
	if _, err := c.parseClient(clientID); err != nil {
		oauthError(w, http.StatusUnauthorized, "invalid_client", "unknown client")
		return
	}
	if res := f.Get("resource"); res != "" && res != c.resource {
		oauthError(w, http.StatusBadRequest, "invalid_target", "unknown resource")
		return
	}

	var userID, orgID string
	switch f.Get("grant_type") {
	case "authorization_code":
		code, err := c.s.store.ConsumeOAuthCode(ctx, hashToken(f.Get("code")))
		if err != nil {
			oauthError(w, http.StatusBadRequest, "invalid_grant", "authorization code is invalid, expired or already used")
			return
		}
		if code.ClientID != clientID || code.RedirectURI != f.Get("redirect_uri") {
			oauthError(w, http.StatusBadRequest, "invalid_grant", "client_id or redirect_uri does not match the authorization request")
			return
		}
		if !pkceMatches(f.Get("code_verifier"), code.CodeChallenge) {
			oauthError(w, http.StatusBadRequest, "invalid_grant", "PKCE verification failed")
			return
		}
		userID, orgID = code.UserID, code.OrganizationID
	case "refresh_token":
		old, err := c.s.store.ConsumeOAuthRefreshToken(ctx, hashToken(f.Get("refresh_token")))
		if err != nil {
			oauthError(w, http.StatusBadRequest, "invalid_grant", "refresh token is invalid, expired or already used")
			return
		}
		if old.ClientID != clientID || old.Resource != c.resource {
			oauthError(w, http.StatusBadRequest, "invalid_grant", "refresh token was issued to another client")
			return
		}
		userID, orgID = old.UserID, old.OrganizationID
	default:
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type", "use authorization_code or refresh_token")
		return
	}

	user, err := c.s.store.GetUserByID(ctx, userID)
	if err != nil || user == nil || !user.IsActive {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "account unavailable")
		return
	}
	access, refresh := randomToken(32), randomToken(32)
	now := time.Now()
	for _, t := range []*domain.OAuthToken{
		{Hash: hashToken(access), Kind: domain.OAuthTokenAccess, ExpiresAt: now.Add(oauthAccessTTL)},
		{Hash: hashToken(refresh), Kind: domain.OAuthTokenRefresh, ExpiresAt: now.Add(oauthRefreshTTL)},
	} {
		t.ClientID, t.UserID, t.OrganizationID, t.Resource = clientID, userID, orgID, c.resource
		if err := c.s.store.CreateOAuthToken(ctx, t); err != nil {
			c.s.logger.Error("oauth token issue failed", "error", err)
			oauthError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "try again later")
			return
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  access,
		"token_type":    "Bearer",
		"expires_in":    int(oauthAccessTTL.Seconds()),
		"refresh_token": refresh,
		"scope":         oauthScope,
	})
}

// pkceMatches checks an RFC 7636 S256 verifier against the stored challenge.
func pkceMatches(verifier, challenge string) bool {
	if len(verifier) < 43 || len(verifier) > 128 {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	got := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(got), []byte(challenge)) == 1
}

// authenticate resolves a bearer token for /mcp. It returns ErrOAuthNotFound for unknown,
// expired or wrong-audience tokens.
func (c *connector) authenticate(ctx context.Context, r *http.Request) (*domain.OAuthToken, error) {
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer ") {
		return nil, errNoToken
	}
	tok, err := c.s.store.GetOAuthAccessToken(ctx, hashToken(strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))))
	if err != nil {
		return nil, err
	}
	if tok.Resource != c.resource {
		return nil, database.ErrOAuthNotFound
	}
	return tok, nil
}

var errNoToken = errors.New("no bearer token")

// dummyPasswordHash is verified against when an email is unknown.
var dummyPasswordHash = func() string {
	h, _ := crypto.HashPassword(randomToken(16))
	return h
}()

func randomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand never fails on supported platforms
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func hashToken(t string) string {
	sum := sha256.Sum256([]byte(t))
	return hex.EncodeToString(sum[:])
}

// failureLimiter counts failed sign-ins per key (email) in memory. It is per API replica; it slows
// down online guessing, it is not an account lockout.
type failureLimiter struct {
	mu      sync.Mutex
	limit   int
	window  time.Duration
	maxKeys int
	fails   map[string][]time.Time
}

func newFailureLimiter(limit int, window time.Duration) *failureLimiter {
	return &failureLimiter{limit: limit, window: window, maxKeys: loginFailMaxKeys, fails: map[string][]time.Time{}}
}

func (l *failureLimiter) recent(key string, now time.Time) []time.Time {
	var keep []time.Time
	for _, t := range l.fails[key] {
		if now.Sub(t) < l.window {
			keep = append(keep, t)
		}
	}
	if len(keep) == 0 {
		delete(l.fails, key)
	} else {
		l.fails[key] = keep
	}
	return keep
}

func (l *failureLimiter) allowed(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.recent(key, time.Now())) < l.limit
}

func (l *failureLimiter) fail(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if _, tracked := l.fails[key]; !tracked && len(l.fails) >= l.maxKeys {
		for k := range l.fails { // bound memory: evict an arbitrary entry (O(1))
			delete(l.fails, k)
			break
		}
	}
	l.fails[key] = append(l.recent(key, now), now)
}

func (l *failureLimiter) reset(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.fails, key)
}

const oauthPageHTML = `<!DOCTYPE html>
<html lang="vi"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Kết nối PostPilot</title>
<style>
body{font-family:-apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif;background:#f4f5f7;color:#1f2328;margin:0;display:flex;min-height:100vh;align-items:center;justify-content:center}
.card{background:#fff;border-radius:14px;box-shadow:0 4px 24px rgba(0,0,0,.08);padding:32px;width:100%;max-width:380px;margin:16px}
h1{font-size:20px;margin:0 0 4px}p{margin:8px 0;line-height:1.5;color:#57606a;font-size:14px}
.app{background:#f6f8fa;border-radius:8px;padding:10px 12px;font-size:14px;margin:16px 0}
label{display:block;font-size:13px;font-weight:600;margin:14px 0 6px}
input[type=email],input[type=password]{width:100%;box-sizing:border-box;padding:10px 12px;border:1px solid #d0d7de;border-radius:8px;font-size:15px}
.org{display:flex;gap:8px;align-items:center;padding:10px 12px;border:1px solid #d0d7de;border-radius:8px;margin:8px 0;font-size:15px}
.err{background:#ffebe9;color:#a40e26;border-radius:8px;padding:10px 12px;font-size:14px;margin:12px 0}
.row{display:flex;gap:8px;margin-top:20px}
button{flex:1;padding:11px;border-radius:8px;border:1px solid #d0d7de;background:#fff;font-size:15px;cursor:pointer}
button.primary{background:#1f6feb;border-color:#1f6feb;color:#fff;font-weight:600}
small{color:#8c959f;font-size:12px}
</style></head><body><div class="card">
<h1>Kết nối PostPilot</h1>
{{if .Params}}
<div class="app"><b>{{.AppName}}</b> muốn truy cập PostPilot thay bạn: xem, tạo, duyệt, lên lịch, đăng và huỷ bài trên mọi kênh bạn có quyền.<br><small>Sau khi đồng ý sẽ quay lại: {{.RedirectHost}}</small></div>
{{end}}
{{if .Error}}<div class="err">{{.Error}}</div>{{end}}
{{if .Params}}
<form method="post" action="/oauth/authorize" autocomplete="on">
{{range $k, $v := .Params}}<input type="hidden" name="{{$k}}" value="{{$v}}">{{end}}
{{if .ChooseOrg}}
<input type="hidden" name="ticket" value="{{.Ticket}}">
<p>Đã đăng nhập: <b>{{.Email}}</b>. Chọn workspace để kết nối:</p>
{{range $i, $o := .Orgs}}<label class="org"><input type="radio" name="org_id" value="{{$o.ID}}" {{if eq $i 0}}checked{{end}}> {{$o.Name}}</label>{{end}}
{{else}}
<label for="email">Email</label><input id="email" type="email" name="email" value="{{.Email}}" required autofocus>
<label for="password">Mật khẩu</label><input id="password" type="password" name="password" required>
{{end}}
<div class="row"><button type="submit" name="action" value="cancel" formnovalidate>Huỷ</button>
<button type="submit" name="action" value="allow" class="primary">{{if .ChooseOrg}}Kết nối{{else}}Đăng nhập và cho phép{{end}}</button></div>
</form>
<p><small>Khi tiếp tục, bạn đồng ý với <a href="{{.Front}}/terms" target="_blank" rel="noopener">Điều khoản</a> và <a href="{{.Front}}/privacy" target="_blank" rel="noopener">Quyền riêng tư</a>.</small></p>
<p><small>Chỉ cho phép nếu bạn vừa bấm kết nối PostPilot trong Claude. Bạn có thể ngắt kết nối bất cứ lúc nào trong phần Connectors của Claude.</small></p>
{{end}}
</div></body></html>`

// handleRevokeConnectorTokens signs the current user out of every connected AI client (remote MCP
// connector) by deleting all of their OAuth access and refresh tokens.
func (s *Server) handleRevokeConnectorTokens(w http.ResponseWriter, r *http.Request) {
	tc := domain.TenantFromContext(r.Context())
	if tc == nil || tc.UserID == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "authentication required"})
		return
	}
	n, err := s.store.DeleteOAuthTokensForUser(r.Context(), tc.UserID)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "could not revoke connector access"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"revoked_tokens": n})
}
