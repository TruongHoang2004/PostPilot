package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/TruongHoang2004/PostPilot/internal/config"
	"github.com/TruongHoang2004/PostPilot/internal/crypto"
	"github.com/TruongHoang2004/PostPilot/internal/database"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/platform/facebook"
)

const testplatSecret = "testplat-client-secret"

// connectablePlatform is TESTPLAT with a connector that needs PKCE, unlike Facebook.
type connectablePlatform struct {
	videoPlatform
	challenge   string
	verifier    string
	exchanges   int
	exchangeErr error
	listErr     error
}

func (p *connectablePlatform) AuthURL(app domain.OAuthApp, req domain.AuthRequest) string {
	p.challenge = req.CodeChallenge
	return "https://testplat.example/consent?" + url.Values{"client": {app.ClientID}, "state": {req.State}, "code_challenge": {req.CodeChallenge}}.Encode()
}

func (p *connectablePlatform) Exchange(_ context.Context, app domain.OAuthApp, code, verifier string) (*domain.ConnectGrant, error) {
	p.exchanges++
	p.verifier = verifier
	if p.exchangeErr != nil {
		return nil, p.exchangeErr
	}
	return &domain.ConnectGrant{AccessToken: app.ClientSecret + "/" + code}, nil
}

func (p *connectablePlatform) ListAccounts(_ context.Context, _ domain.OAuthApp, grant domain.ConnectGrant) (*domain.ConnectListing, error) {
	if p.listErr != nil {
		return nil, p.listErr
	}
	return &domain.ConnectListing{AccountID: "tp-user", AccountName: "TP User", Accounts: []domain.ConnectableAccount{
		{ExternalID: "s1", Name: "Studio One", AccessToken: grant.AccessToken},
	}}, nil
}

type platformFixture struct {
	*connectFixture
	plat *connectablePlatform
	logs *bytes.Buffer
}

func newPlatformFixture(t *testing.T) *platformFixture {
	t.Helper()
	f := &platformFixture{newConnectFixture(t, &connectGraph{}), &connectablePlatform{}, &bytes.Buffer{}}
	registry, err := domain.NewPublisherRegistry(facebook.NewPublisherAdapter(f.s.fbClient), f.plat)
	if err != nil {
		t.Fatal(err)
	}
	f.s.registry = registry
	f.s.logger = slog.New(slog.NewTextHandler(f.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	f.s.oauthApp = func(p domain.PlatformType) (config.OAuthAppConfig, bool) {
		if p == "TESTPLAT" {
			return config.OAuthAppConfig{
				OAuthApp:    domain.OAuthApp{ClientID: "tp-client", ClientSecret: testplatSecret, RedirectURI: connectFront + "/api/v1/auth/testplat/callback"},
				ClientIDEnv: "TESTPLAT_CLIENT_ID", RedirectEnv: "TESTPLAT_REDIRECT_URI",
			}, true
		}
		return f.s.cfg.OAuthApp(p)
	}
	return f
}

func (f *platformFixture) get(t *testing.T, role, path string, cookie *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("GET", path, nil)
	if role != "" {
		authenticateTestRole(t, f.s, req, role, "")
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	return rec
}

// begin starts connecting TESTPLAT and returns the state cookie.
func (f *platformFixture) begin(t *testing.T) *http.Cookie {
	t.Helper()
	rec := f.get(t, "OWNER", "/api/v1/auth/testplat/login", nil)
	if rec.Code != 200 || len(rec.Result().Cookies()) != 1 {
		t.Fatalf("login: %d %s", rec.Code, rec.Body.String())
	}
	return rec.Result().Cookies()[0]
}

func (f *platformFixture) finish(t *testing.T, platform, query string, cookie *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	return f.get(t, "", "/api/v1/auth/"+platform+"/callback?"+query+"&state="+url.QueryEscape(cookie.Value), cookie)
}

// ownerUnknown is a store that cannot say whose an account is.
type ownerUnknown struct{ database.Store }

func (ownerUnknown) FindChannelOrganization(context.Context, domain.PlatformType, string) (string, error) {
	return "", errors.New("db down")
}

// How many accounts are connected already is told on Facebook, where there are several, and never as "0" elsewhere.
func TestNothingIsConnectedYet(t *testing.T) {
	f := newPlatformFixture(t)
	f.s.store = ownerUnknown{f.s.store}
	wantRedirect(t, f.finish(t, "testplat", "code=c1", f.begin(t)), connectFailure("cannot check Studio s1; retry after storage is available"))
	state, cookie := f.start(t)
	wantRedirect(t, f.callback("code=c&state="+url.QueryEscape(state), cookie), connectFailure("connected 0 Pages; cannot check Page p1; retry after storage is available"))
}

func TestConnectAnotherPlatformThroughThePort(t *testing.T) {
	f := newPlatformFixture(t)
	cookie := f.begin(t)
	if f.plat.challenge == "" {
		t.Fatal("the consent URL needs a PKCE challenge")
	}
	wantRedirect(t, f.finish(t, "testplat", "code=c1", cookie), "/?oauth=success&count=1")
	if crypto.PKCEChallenge(f.plat.verifier) != f.plat.challenge {
		t.Fatal("the verifier must match the challenge of the same attempt")
	}
	list := f.channels(t)
	if len(list) != 1 || list[0].Platform != "TESTPLAT" || list[0].ExternalID != "s1" || list[0].OrganizationID != domain.DefaultOrganizationID ||
		list[0].ConnectedAccountID != "tp-user" || len(f.graph.calls) != 0 {
		t.Fatalf("unexpected channels %+v, Graph calls %q", list, f.graph.calls)
	}
	if token, _ := f.s.cipher.Decrypt(list[0].EncryptedAccessToken); token != testplatSecret+"/c1" {
		t.Fatal("the account token must be stored encrypted")
	}

	first := f.plat.verifier
	wantRedirect(t, f.finish(t, "testplat", "code=c2", f.begin(t)), "/?oauth=success&count=1")
	if f.plat.verifier == first {
		t.Fatal("each attempt needs its own verifier")
	}
	if rec := f.get(t, "MEMBER", "/api/v1/auth/testplat/login", nil); rec.Code != 403 {
		t.Fatalf("a member must not connect accounts, got %d", rec.Code)
	}
}

// The workspace and user come from the signed state, never from the callback request.
func TestConnectStoresInTheWorkspaceThatStarted(t *testing.T) {
	f := newPlatformFixture(t)
	reg := httptest.NewRecorder()
	f.h.ServeHTTP(reg, httptest.NewRequest("POST", "/api/v1/auth/register", strings.NewReader(`{"email":"second@connect.test","password":"SuperSecretPassword123","full_name":"Second Owner"}`)))
	var account struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(reg.Body.Bytes(), &account); err != nil || account.Token == "" {
		t.Fatalf("register: %d %s", reg.Code, reg.Body.String())
	}
	claims, err := crypto.VerifyJWT(account.Token, f.s.cfg.APIAdminKey)
	if err != nil || claims.OrganizationID == "" || claims.OrganizationID == domain.DefaultOrganizationID {
		t.Fatalf("a second workspace is needed: %+v %v", claims, err)
	}

	req := httptest.NewRequest("GET", "/api/v1/auth/testplat/login", nil)
	req.Header.Set("Authorization", "Bearer "+account.Token)
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("login: %d %s", rec.Code, rec.Body.String())
	}
	cookie := rec.Result().Cookies()[0]
	req = httptest.NewRequest("GET", "/api/v1/auth/testplat/callback?code=c&org_id="+domain.DefaultOrganizationID+"&state="+url.QueryEscape(cookie.Value), nil)
	req.Header.Set("X-Organization-Id", domain.DefaultOrganizationID)
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	wantRedirect(t, rec, "/?oauth=success&count=1")

	if len(f.channels(t)) != 0 || len(f.connections(t)) != 0 {
		t.Fatal("nothing may be stored in the workspace named by the request")
	}
	ctx := domain.WithTenantContext(t.Context(), &domain.TenantContext{OrganizationID: claims.OrganizationID, UserID: claims.UserID})
	channels, _ := f.s.store.ListChannels(ctx)
	connections, _ := f.s.store.ListConnections(ctx)
	if len(channels) != 1 || len(connections) != 1 || connections[0].ConnectedByUserID != claims.UserID {
		t.Fatalf("got channels %+v connections %+v", channels, connections)
	}
}

func TestConnectWithoutFacebook(t *testing.T) {
	f := newPlatformFixture(t)
	f.s.fbClient = nil
	state := crypto.SignOAuthState(crypto.OAuthFlow{Purpose: crypto.OAuthSignIn, Platform: "FACEBOOK"}, f.s.cfg.APIAdminKey)
	cookie := &http.Cookie{Name: "__Host-postpilot-oauth-state", Value: state}
	wantRedirect(t, f.finish(t, "facebook", "code=c", cookie), connectFailure("facebook client is not configured"))

	registry, err := domain.NewPublisherRegistry(f.plat)
	if err != nil {
		t.Fatal(err)
	}
	f.s.registry = registry
	wantBody(t, f.exchange(t, "OWNER", `{"short_lived_user_token":"x"}`), 502, `{"error":"facebook client is not configured"}`)
}

func TestConnectAnotherPlatformWording(t *testing.T) {
	f := newPlatformFixture(t)
	f.take(t, "unrelated")
	other := domain.WithTenantContext(t.Context(), &domain.TenantContext{OrganizationID: "11111111-2222-3333-4444-555555555555"})
	if _, err := f.s.store.UpsertChannel(other, &domain.Channel{Platform: "TESTPLAT", ExternalID: "s1", Name: "x", EncryptedAccessToken: "x", IsActive: true}); err != nil {
		t.Fatal(err)
	}
	wantRedirect(t, f.finish(t, "testplat", "code=c", f.begin(t)),
		connectFailure("Các tài khoản TestPlat sau đã được liên kết với một workspace khác nên không thể kết nối lại: Studio One"))

	app := f.s.oauthApp
	f.s.oauthApp = func(p domain.PlatformType) (config.OAuthAppConfig, bool) {
		c, ok := app(p)
		c.ClientID = ""
		return c, ok
	}
	wantBody(t, f.get(t, "OWNER", "/api/v1/auth/testplat/login", nil), 400, `{"error":"TESTPLAT_CLIENT_ID is not configured in .env"}`)
	f.s.oauthApp = func(p domain.PlatformType) (config.OAuthAppConfig, bool) {
		c, ok := app(p)
		c.RedirectURI = "https://elsewhere.example/api/v1/auth/testplat/callback"
		return c, ok
	}
	wantBody(t, f.get(t, "OWNER", "/api/v1/auth/testplat/login", nil), 400, `{"error":"TESTPLAT_REDIRECT_URI must use the frontend origin and /api/v1/auth/testplat/callback so the browser can bind OAuth securely"}`)
}

func TestConnectStateIsBoundToPlatformAndPurpose(t *testing.T) {
	f := newPlatformFixture(t)
	for name, tc := range map[string]struct{ callback, purpose, platform string }{
		"connect for another platform": {"testplat", crypto.OAuthConnect, "FACEBOOK"},
		"connect back on Facebook":     {"facebook", crypto.OAuthConnect, "TESTPLAT"},
		"sign-in on another platform":  {"testplat", crypto.OAuthSignIn, "TESTPLAT"},
		"link on another platform":     {"testplat", crypto.OAuthLink, "TESTPLAT"},
		"unknown purpose":              {"testplat", "export", "TESTPLAT"},
		"no purpose":                   {"testplat", "", "TESTPLAT"},
		"no purpose on Facebook":       {"facebook", "", "FACEBOOK"},
		"no platform":                  {"facebook", crypto.OAuthSignIn, ""},
	} {
		t.Run(name, func(t *testing.T) {
			state := crypto.SignOAuthState(crypto.OAuthFlow{Purpose: tc.purpose, Platform: tc.platform, OrgID: domain.DefaultOrganizationID, UserID: domain.DefaultUserID}, f.s.cfg.APIAdminKey)
			cookie := &http.Cookie{Name: "__Host-postpilot-oauth-state", Value: state}
			wantRedirect(t, f.finish(t, tc.callback, "code=c", cookie), connectFailure("invalid or expired oauth state: invalid oauth state"))
		})
	}
	if f.plat.exchanges != 0 || len(f.graph.calls) != 0 || len(f.channels(t)) != 0 || len(f.connections(t)) != 0 {
		t.Fatal("a refused state must not reach the platform or storage")
	}
}

func TestConnectNeverShowsAdapterOrProviderErrors(t *testing.T) {
	leak := &url.Error{Op: "Post", URL: "https://testplat.example/token?client_secret=" + testplatSecret + "&code=the-code", Err: errors.New("timeout")}
	const generic = "TestPlat could not complete the connection; try again"
	for name, tc := range map[string]struct {
		exchangeErr, listErr error
		query, want          string
	}{
		"exchange error":  {leak, nil, "code=the-code", generic},
		"listing error":   {nil, leak, "code=the-code", generic},
		"adapter message": {&domain.ConnectError{Message: "TestPlat has no studio"}, nil, "code=the-code", "TestPlat has no studio"},
		"wrapped message": {errors.Join(leak, &domain.ConnectError{Message: "TestPlat has no studio"}), nil, "code=the-code", "TestPlat has no studio"},
		"denied":          {nil, nil, "error=access_denied", "TestPlat access was not granted"},
		"hostile text":    {nil, nil, "error=server_error&error_description=" + url.QueryEscape("call +1 555 "+testplatSecret), generic},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPlatformFixture(t)
			f.plat.exchangeErr, f.plat.listErr = tc.exchangeErr, tc.listErr
			cookie := f.begin(t)
			rec := f.finish(t, "testplat", tc.query, cookie)
			wantRedirect(t, rec, connectFailure(tc.want))
			out := f.logs.String() + rec.Header().Get("Location") + rec.Body.String()
			for _, secret := range []string{testplatSecret, "the-code", crypto.PKCEVerifier(cookie.Value, f.s.cfg.APIAdminKey)} {
				if strings.Contains(out, secret) {
					t.Fatalf("a secret reached the response or the log: %s", out)
				}
			}
			if len(f.channels(t)) != 0 || len(f.connections(t)) != 0 {
				t.Fatal("a failure must store nothing")
			}
		})
	}
}

func TestFailedListingKeepsAnExistingConnection(t *testing.T) {
	graph := &connectGraph{}
	f := newConnectFixture(t, graph)
	state, cookie := f.start(t)
	wantRedirect(t, f.callback("code=c&state="+url.QueryEscape(state), cookie), "/?oauth=success&count=2")
	before := f.connections(t)
	graph.fail = "accounts"
	state, cookie = f.start(t)
	f.callback("code=c&state="+url.QueryEscape(state), cookie)
	after := f.connections(t)
	if len(before) != 1 || len(after) != 1 || after[0].ID != before[0].ID || after[0].AccountID != before[0].AccountID || len(f.channels(t)) != 2 {
		t.Fatalf("connection changed: before %+v after %+v", before, after)
	}
}

// Every route under /api/v1/auth needs a bearer except the ones a browser reaches without one.
func TestAuthRoutesArePrivateByDefault(t *testing.T) {
	source, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatal(err)
	}
	f := newPlatformFixture(t)
	public := map[string]bool{
		"POST /api/v1/auth/register": true, "POST /api/v1/auth/login": true, "GET /api/v1/auth/facebook/signin": true,
		"GET /api/v1/auth/facebook/callback": true, "GET /api/v1/auth/testplat/callback": true,
	}
	routes := []string{
		"GET /api/v1/auth/unknown/callback", "GET /api/v1/auth/FACEBOOK/callback", "GET /api/v1/auth/facebook/callback/", "GET /api/v1/auth//callback",
		"GET /api/v1/auth/callback", "GET /api/v1/auth/facebook/x/callback", "GET /api/v1/auth/%20facebook/callback",
		"POST /api/v1/auth/facebook/callback", "DELETE /api/v1/auth/testplat/callback", "HEAD /api/v1/auth/testplat/callback",
	}
	found := regexp.MustCompile(`"([A-Z]+ /api/v1/auth/[^"]*)"`).FindAllStringSubmatch(string(source), -1)
	if len(found) < 9 {
		t.Fatalf("auth routes not found in server.go: %v", found)
	}
	for _, m := range found {
		if !strings.Contains(m[1], "{platform}") {
			routes = append(routes, m[1])
			continue
		}
		routes = append(routes, strings.Replace(m[1], "{platform}", "facebook", 1), strings.Replace(m[1], "{platform}", "testplat", 1))
	}
	seen := map[string]bool{}
	for _, route := range routes {
		seen[route] = true
		method, path, _ := strings.Cut(route, " ")
		rec := httptest.NewRecorder()
		f.h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader("{}")))
		private := rec.Code == 401 && strings.Contains(rec.Body.String(), "authentication required")
		if private == public[route] {
			t.Errorf("%s: public=%v but got %d %s", route, public[route], rec.Code, rec.Body.String())
		}
	}
	for route := range public {
		if !seen[route] {
			t.Errorf("public route %s is not registered", route)
		}
	}
}

func TestConnectUnknownPlatforms(t *testing.T) {
	f := newPlatformFixture(t)
	for _, segment := range []string{"unknown", "FACEBOOK", "Testplat", "%20facebook"} {
		for _, step := range []string{"login", "callback"} {
			wantBody(t, f.get(t, "OWNER", "/api/v1/auth/"+segment+"/"+step, nil), 404, `{"error":"unknown platform"}`)
		}
	}
	// Registered but without application settings, or without a connector: not connectable and not public.
	f.s.oauthApp = f.s.cfg.OAuthApp
	wantBody(t, f.get(t, "OWNER", "/api/v1/auth/testplat/login", nil), 404, `{"error":"unknown platform"}`)
	if rec := f.get(t, "", "/api/v1/auth/testplat/callback", nil); rec.Code != 401 {
		t.Fatalf("a platform without settings has no public callback, got %d", rec.Code)
	}
	s, h, _ := setupPlatformServer(t)
	s.oauthApp = func(domain.PlatformType) (config.OAuthAppConfig, bool) { return config.OAuthAppConfig{}, true }
	wantBody(t, callAPI(t, s, h, "GET", "/api/v1/auth/testplat/login", ""), 404, `{"error":"unknown platform"}`)
}
