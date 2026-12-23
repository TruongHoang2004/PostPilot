package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/database"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/platform/facebook"
)

// These tests pin what connecting Facebook Pages does today: URLs, redirects, cookie, Graph calls and stored
// rows. They were written against the Facebook-only handlers, before the connector port existed.

const (
	connectFront    = "https://postpilot.example.com"
	connectCallback = connectFront + "/api/v1/auth/facebook/callback"
	connectSecret   = "app-secret-value"
)

// connectGraph fakes the Graph calls of the connect flow. A path in fail answers with a Graph error.
type connectGraph struct {
	fail  string // "code", "long", "me" or "accounts"
	pages string
	calls []string
}

func (g *connectGraph) RoundTrip(r *http.Request) (*http.Response, error) {
	q := r.URL.Query()
	step, body := "", ""
	switch {
	case strings.HasSuffix(r.URL.Path, "/oauth/access_token") && q.Get("grant_type") == "":
		step, body = "code", `{"access_token":"short-token"}`
	case strings.HasSuffix(r.URL.Path, "/oauth/access_token"):
		step, body = "long", `{"access_token":"long-token"}`
	case strings.HasSuffix(r.URL.Path, "/me"):
		step, body = "me", `{"id":"fb-user-1","name":"Nguyen Van A"}`
	case strings.HasSuffix(r.URL.Path, "/me/accounts"):
		step, body = "accounts", g.pages
	}
	g.calls = append(g.calls, step+" "+q.Encode())
	status := http.StatusOK
	if step == g.fail {
		status, body = http.StatusBadRequest, `{"error":{"message":"graph says no `+connectSecret+`","code":100}}`
	}
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
}

const twoPages = `{"data":[{"id":"p1","name":"Shop A","category":"Shop","access_token":"page-token-1"},{"id":"p2","name":"Shop B","category":"Cafe","access_token":"page-token-2"}]}`

type connectFixture struct {
	s     *Server
	h     http.Handler
	graph *connectGraph
}

func newConnectFixture(t *testing.T, graph *connectGraph) *connectFixture {
	t.Helper()
	s, h, _ := setupTestServer(t)
	if graph.pages == "" {
		graph.pages = twoPages
	}
	s.fbClient = facebook.NewClient("https://graph.facebook.com", "v20.0").WithHTTPClient(&http.Client{Transport: graph})
	s.registry = testRegistry(t, s.fbClient)
	s.cfg.FBAppID, s.cfg.FBAppSecret = "app-id", connectSecret
	s.cfg.FrontendURL, s.cfg.FBRedirectURI = connectFront, connectCallback
	return &connectFixture{s, h, graph}
}

func (f *connectFixture) login(t *testing.T, role string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("GET", "/api/v1/auth/facebook/login", nil)
	authenticateTestRole(t, f.s, req, role, "")
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	return rec
}

// start begins a connect as the workspace owner and returns the signed state and its cookie.
func (f *connectFixture) start(t *testing.T) (string, *http.Cookie) {
	t.Helper()
	rec := f.login(t, "OWNER")
	var data map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &data); err != nil || rec.Code != 200 {
		t.Fatalf("login: %d %s", rec.Code, rec.Body.String())
	}
	dialog, _ := url.Parse(data["oauth_login_url"])
	return dialog.Query().Get("state"), rec.Result().Cookies()[0]
}

func (f *connectFixture) callback(query string, cookie *http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", "/api/v1/auth/facebook/callback?"+query, nil)
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	return rec
}

func (f *connectFixture) channels(t *testing.T) []domain.Channel {
	t.Helper()
	list, err := f.s.store.ListChannels(domain.WithTenantContext(t.Context(), domain.DefaultTenantContext()))
	if err != nil {
		t.Fatal(err)
	}
	return list
}

func (f *connectFixture) connections(t *testing.T) []domain.ChannelConnection {
	t.Helper()
	list, err := f.s.store.ListConnections(domain.WithTenantContext(t.Context(), domain.DefaultTenantContext()))
	if err != nil {
		t.Fatal(err)
	}
	return list
}

// take stores a Page in another workspace.
func (f *connectFixture) take(t *testing.T, id string) {
	t.Helper()
	other := &domain.TenantContext{OrganizationID: "11111111-2222-3333-4444-555555555555"}
	if _, err := f.s.store.UpsertChannel(domain.WithTenantContext(t.Context(), other), &domain.Channel{Platform: domain.PlatformFacebook, ExternalID: id, Name: "taken", EncryptedAccessToken: "x", TokenStatus: domain.TokenStatusActive, IsActive: true}); err != nil {
		t.Fatal(err)
	}
}

func wantRedirect(t *testing.T, rec *httptest.ResponseRecorder, want string) {
	t.Helper()
	if got := rec.Header().Get("Location"); rec.Code != http.StatusTemporaryRedirect || got != connectFront+want {
		t.Fatalf("want 307 %s\n got %d %s", want, rec.Code, got)
	}
}

func connectFailure(message string) string {
	return "/?oauth=error&message=" + url.QueryEscape(message)
}

func TestConnectLoginDialogAndCookie(t *testing.T) {
	f := newConnectFixture(t, &connectGraph{})
	rec := f.login(t, "OWNER")
	var data map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &data)
	dialog, err := url.Parse(data["oauth_login_url"])
	if err != nil || rec.Code != 200 || len(data) != 1 {
		t.Fatalf("login: %d %s", rec.Code, rec.Body.String())
	}
	q := dialog.Query()
	state := q.Get("state")
	if dialog.Host != "www.facebook.com" || dialog.Path != "/v20.0/dialog/oauth" || q.Get("client_id") != "app-id" ||
		q.Get("redirect_uri") != connectCallback || q.Get("response_type") != "code" || state == "" || q.Has("code_challenge") ||
		!strings.Contains(q.Get("scope"), "pages_manage_posts") {
		t.Fatalf("unexpected dialog URL %s", dialog)
	}
	// Scopes belong to the Facebook client; the flow must pass its URL on without adding anything.
	if want := facebook.NewClient("", "v20.0").BuildOAuthLoginURL("app-id", connectCallback, state); dialog.String() != want {
		t.Fatalf("dialog URL changed\n got %s\nwant %s", dialog, want)
	}
	c := rec.Result().Cookies()
	if len(c) != 1 || c[0].Name != "__Host-postpilot-oauth-state" || c[0].Value != state || c[0].Path != "/" || c[0].MaxAge != 600 ||
		!c[0].HttpOnly || !c[0].Secure || c[0].SameSite != http.SameSiteLaxMode {
		t.Fatalf("unexpected cookie %+v", c)
	}
}

func TestConnectLoginRefusals(t *testing.T) {
	f := newConnectFixture(t, &connectGraph{})
	if rec := f.login(t, "MEMBER"); rec.Code != 403 {
		t.Fatalf("a member must not connect accounts, got %d", rec.Code)
	}
	for _, id := range []string{"", "your_facebook_app_id"} {
		f.s.cfg.FBAppID = id
		wantBody(t, f.login(t, "OWNER"), 400, `{"error":"FB_APP_ID is not configured in .env"}`)
	}
	f.s.cfg.FBAppID = "app-id"
	for _, uri := range []string{"https://other.example.com/api/v1/auth/facebook/callback", "http://postpilot.example.com/api/v1/auth/facebook/callback"} {
		f.s.cfg.FBRedirectURI = uri
		wantBody(t, f.login(t, "OWNER"), 400, `{"error":"FB_REDIRECT_URI must use the frontend origin and /api/v1/auth/facebook/callback so the browser can bind OAuth securely"}`)
	}
}

func TestConnectCallbackStoresPages(t *testing.T) {
	f := newConnectFixture(t, &connectGraph{})
	state, cookie := f.start(t)
	rec := f.callback("code=the-code&state="+url.QueryEscape(state), cookie)
	wantRedirect(t, rec, "/?oauth=success&count=2")
	if c := rec.Result().Cookies(); len(c) != 1 || c[0].Name != cookie.Name || c[0].Value != "" || c[0].MaxAge != -1 {
		t.Fatalf("the state cookie must be cleared, got %+v", c)
	}
	enc := func(kv ...string) string {
		v := url.Values{}
		for i := 0; i < len(kv); i += 2 {
			v.Set(kv[i], kv[i+1])
		}
		return v.Encode()
	}
	want := []string{
		"code " + enc("client_id", "app-id", "client_secret", connectSecret, "redirect_uri", connectCallback, "code", "the-code"),
		"long " + enc("grant_type", "fb_exchange_token", "client_id", "app-id", "client_secret", connectSecret, "fb_exchange_token", "short-token"),
		"me " + enc("fields", "id,name", "access_token", "long-token"),
		"accounts " + enc("fields", "id,name,category,access_token", "access_token", "long-token"),
	}
	if !reflect.DeepEqual(f.graph.calls, want) {
		t.Fatalf("Graph calls changed\n got %q\nwant %q", f.graph.calls, want)
	}

	got := map[string]string{}
	for _, ch := range f.channels(t) {
		token, err := f.s.cipher.Decrypt(ch.EncryptedAccessToken)
		if err != nil || ch.EncryptedAccessToken == token {
			t.Fatalf("the token must be stored encrypted: %v", err)
		}
		if ch.Platform != domain.PlatformFacebook || ch.TokenStatus != domain.TokenStatusActive || !ch.IsActive ||
			ch.OrganizationID != domain.DefaultOrganizationID || ch.ConnectedAccountID != "fb-user-1" || ch.ConnectedAccountName != "Nguyen Van A" || ch.ConnectedByUserID != domain.DefaultUserID {
			t.Fatalf("unexpected channel %+v", ch)
		}
		got[ch.ExternalID] = ch.Name + "|" + ch.Category + "|" + token
	}
	if !reflect.DeepEqual(got, map[string]string{"p1": "Shop A|Shop|page-token-1", "p2": "Shop B|Cafe|page-token-2"}) {
		t.Fatalf("unexpected channels %v", got)
	}

	if rec := f.callback("code=the-code&state="+url.QueryEscape(state), cookie); rec.Code != 403 || rec.Body.String() != "OAuth session expired or already used\n" || len(f.graph.calls) != 4 {
		t.Fatalf("a state must work once, got %d and %d Graph calls", rec.Code, len(f.graph.calls))
	}
}

func TestConnectWithoutAccountInfoStillStoresPages(t *testing.T) {
	f := newConnectFixture(t, &connectGraph{fail: "me"})
	state, cookie := f.start(t)
	wantRedirect(t, f.callback("code=c&state="+url.QueryEscape(state), cookie), "/?oauth=success&count=2")
	if list := f.channels(t); len(list) != 2 || list[0].ConnectionID != "" {
		t.Fatalf("Pages must be stored without a connection: %+v", list)
	}
}

func TestConnectSkipsPagesOfAnotherWorkspace(t *testing.T) {
	f := newConnectFixture(t, &connectGraph{})
	f.take(t, "p2")
	state, cookie := f.start(t)
	wantRedirect(t, f.callback("code=c&state="+url.QueryEscape(state), cookie), "/?oauth=success&count=1&skipped=Shop+B")
	if list := f.channels(t); len(list) != 1 || list[0].ExternalID != "p1" {
		t.Fatalf("only the free Page may be stored: %+v", list)
	}

	f = newConnectFixture(t, &connectGraph{})
	f.take(t, "p1")
	f.take(t, "p2")
	state, cookie = f.start(t)
	wantRedirect(t, f.callback("code=c&state="+url.QueryEscape(state), cookie),
		connectFailure("Các Fanpage sau đã được liên kết với một workspace khác nên không thể kết nối lại: Shop A, Shop B"))
}

func TestConnectCallbackFailures(t *testing.T) {
	for name, tc := range map[string]struct{ fail, query, want string }{
		"code exchange":  {"code", "code=c", connectFailure("Facebook token exchange failed; verify app configuration and reconnect")},
		"long exchange":  {"long", "code=c", connectFailure("Facebook token exchange failed; verify the app configuration and reconnect")},
		"page listing":   {"accounts", "code=c", connectFailure("cannot load Facebook Pages; reconnect and verify Page permissions")},
		"provider error": {"", "error=access_denied&error_description=" + url.QueryEscape("Permissions error"), connectFailure("Permissions error")},
		"missing code":   {"", "", connectFailure("missing oauth code parameter")},
	} {
		t.Run(name, func(t *testing.T) {
			f := newConnectFixture(t, &connectGraph{fail: tc.fail})
			state, cookie := f.start(t)
			rec := f.callback(tc.query+"&state="+url.QueryEscape(state), cookie)
			wantRedirect(t, rec, tc.want)
			if strings.Contains(rec.Header().Get("Location"), connectSecret) || len(f.channels(t)) != 0 {
				t.Fatal("a failure must store no channel and reveal no provider text")
			}
			wantConnections := 0
			if tc.fail == "accounts" {
				wantConnections = 1 // the account is recorded before its Pages are listed
			}
			if got := f.connections(t); len(got) != wantConnections {
				t.Fatalf("want %d connections, got %+v", wantConnections, got)
			}
		})
	}
}

func TestConnectCallbackRefusesForgedStateAndRevokedAdmin(t *testing.T) {
	f := newConnectFixture(t, &connectGraph{})
	_, cookie := f.start(t)
	forged := *cookie
	forged.Value = "forged.state"
	wantRedirect(t, f.callback("code=c&state=forged.state", &forged), connectFailure("invalid or expired oauth state: invalid oauth state"))

	// An admin starts connecting and loses the role, or the membership, before coming back.
	ctx := domain.WithTenantContext(t.Context(), domain.DefaultTenantContext())
	for name, revoke := range map[string]func(userID string) error{
		"demoted": func(id string) error {
			return f.s.store.UpdateOrganizationMemberRole(ctx, domain.DefaultOrganizationID, id, domain.OrgRoleMember)
		},
		"removed": func(id string) error {
			return f.s.store.RemoveOrganizationMember(ctx, domain.DefaultOrganizationID, id)
		},
	} {
		user, err := f.s.store.CreateUser(ctx, &domain.User{Email: name + "@connect.test", IsActive: true})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.store.AddOrganizationMember(ctx, &domain.OrganizationMember{OrganizationID: domain.DefaultOrganizationID, UserID: user.ID, OrgRole: domain.OrgRoleAdmin}); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("GET", "/api/v1/auth/facebook/login", nil)
		authenticateTestRole(t, f.s, req, "ADMIN", user.ID)
		rec := httptest.NewRecorder()
		f.h.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("an admin may connect, got %d", rec.Code)
		}
		state := rec.Result().Cookies()[0]
		if err := revoke(user.ID); err != nil {
			t.Fatal(err)
		}
		if rec := f.callback("code=c&state="+url.QueryEscape(state.Value), state); rec.Code != 403 || rec.Body.String() != "OAuth workspace access revoked\n" {
			t.Fatalf("%s admin got %d %q", name, rec.Code, rec.Body.String())
		}
	}
	if len(f.graph.calls) != 0 {
		t.Fatalf("no provider call may happen, got %q", f.graph.calls)
	}
}

func (f *connectFixture) exchange(t *testing.T, role, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("POST", "/api/v1/auth/facebook/exchange-token", strings.NewReader(body))
	authenticateTestRole(t, f.s, req, role, "")
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	return rec
}

func TestExchangeUserToken(t *testing.T) {
	f := newConnectFixture(t, &connectGraph{})
	const body = `{"short_lived_user_token":" short-token "}`
	if rec := f.exchange(t, "MEMBER", body); rec.Code != 403 {
		t.Fatalf("member got %d", rec.Code)
	}
	wantBody(t, f.exchange(t, "OWNER", `{"short_lived_user_token":" "}`), 400, `{"error":"short_lived_user_token is required"}`)

	rec := f.exchange(t, "OWNER", body)
	var out struct {
		Message  string           `json:"message"`
		Imported int              `json:"imported_count"`
		Channels []domain.Channel `json:"channels"`
		Skipped  []string         `json:"skipped_pages"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != 200 || out.Imported != 2 || len(out.Channels) != 2 || out.Skipped != nil ||
		out.Message != "Permanent Channel Access Tokens synchronized and encrypted successfully" || out.Channels[0].MaskedToken == "" {
		t.Fatalf("exchange: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "page-token-1") || strings.Contains(rec.Body.String(), "long-token") {
		t.Fatal("a token leaked into the response")
	}
	if len(f.graph.calls) != 3 || !strings.HasPrefix(f.graph.calls[0], "long ") || !strings.Contains(f.graph.calls[0], "fb_exchange_token=short-token") {
		t.Fatalf("unexpected Graph calls %q", f.graph.calls)
	}

	f = newConnectFixture(t, &connectGraph{fail: "long"})
	wantBody(t, f.exchange(t, "OWNER", body), 502, `{"error":"Facebook token exchange failed; verify the app configuration and reconnect"}`)

	// Without an app secret the given token is used as it is.
	f = newConnectFixture(t, &connectGraph{})
	for name, app := range map[string][2]string{"no secret": {"app-id", ""}, "no id": {"", connectSecret}, "placeholder id": {"your_facebook_app_id", "your_facebook_app_secret"}} {
		f = newConnectFixture(t, &connectGraph{})
		f.s.cfg.FBAppID, f.s.cfg.FBAppSecret = app[0], app[1]
		if rec := f.exchange(t, "OWNER", body); rec.Code != 200 || len(f.channels(t)) != 2 || len(f.graph.calls) != 2 || f.graph.calls[0] != "me access_token=short-token&fields=id%2Cname" {
			t.Fatalf("%s: %d %q", name, rec.Code, f.graph.calls)
		}
	}
}

func TestExchangeUserTokenWithNothingToImport(t *testing.T) {
	const body = `{"short_lived_user_token":"short-token"}`
	const reply = `{"channels":null,"imported_count":0,"message":"Permanent Channel Access Tokens synchronized and encrypted successfully","skipped_pages":%s}`
	f := newConnectFixture(t, &connectGraph{pages: `{"data":[]}`})
	wantBody(t, f.exchange(t, "OWNER", body), 200, fmt.Sprintf(reply, "null"))

	f = newConnectFixture(t, &connectGraph{})
	f.take(t, "p1")
	f.take(t, "p2")
	wantBody(t, f.exchange(t, "OWNER", body), 200, fmt.Sprintf(reply, `["Shop A","Shop B"]`))
}

// connectFailStore fails one storage step of the connect flow; Page steps fail for the second Page only.
type connectFailStore struct {
	database.Store
	step string
}

func (s connectFailStore) CreateOAuthState(ctx context.Context, hash string, expires time.Time) error {
	if s.step == "state" {
		return errors.New("db down")
	}
	return s.Store.CreateOAuthState(ctx, hash, expires)
}

func (s connectFailStore) UpsertConnection(ctx context.Context, c *domain.ChannelConnection) (*domain.ChannelConnection, error) {
	if s.step == "connection" {
		return nil, errors.New("db down")
	}
	return s.Store.UpsertConnection(ctx, c)
}

func (s connectFailStore) FindChannelOrganization(ctx context.Context, p domain.PlatformType, id string) (string, error) {
	if s.step == "owner" && id == "p2" {
		return "", errors.New("db down")
	}
	return s.Store.FindChannelOrganization(ctx, p, id)
}

func (s connectFailStore) UpsertChannel(ctx context.Context, c *domain.Channel) (*domain.Channel, error) {
	if s.step == "channel" && c.ExternalID == "p2" {
		return nil, errors.New("db down")
	}
	return s.Store.UpsertChannel(ctx, c)
}

func TestConnectStorageFailures(t *testing.T) {
	f := newConnectFixture(t, &connectGraph{})
	f.s.store = connectFailStore{f.s.store, "state"}
	rec := f.login(t, "OWNER")
	wantBody(t, rec, 503, `{"error":"cannot start secure OAuth session"}`)
	if len(rec.Result().Cookies()) != 0 {
		t.Fatal("no cookie may be set for a state that was not stored")
	}
	for step, tc := range map[string]struct {
		message string
		saved   int
	}{
		"connection": {"cannot record the Facebook connection; retry after storage is available", 0},
		"owner":      {"connected 1 Pages; cannot check Page p2; retry after storage is available", 1},
		"channel":    {"connected 1 Pages; could not save Page p2; retry after storage is available", 1},
	} {
		t.Run(step, func(t *testing.T) {
			f := newConnectFixture(t, &connectGraph{})
			f.s.store = connectFailStore{f.s.store, step}
			state, cookie := f.start(t)
			wantRedirect(t, f.callback("code=c&state="+url.QueryEscape(state), cookie), connectFailure(tc.message))
			if got := f.channels(t); len(got) != tc.saved {
				t.Fatalf("want %d saved channels, got %+v", tc.saved, got)
			}
		})
	}
}

func TestConnectCallbackNeedsTheBrowserThatStarted(t *testing.T) {
	f := newConnectFixture(t, &connectGraph{})
	state, cookie := f.start(t)
	other := *cookie
	other.Value = "someone-else"
	for name, c := range map[string]*http.Cookie{"no cookie": nil, "other cookie": &other} {
		rec := f.callback("code=c&state="+url.QueryEscape(state), c)
		if rec.Code != 403 || rec.Body.String() != "OAuth browser session mismatch; reconnect from PostPilot\n" {
			t.Fatalf("%s: %d %q", name, rec.Code, rec.Body.String())
		}
		if cleared := rec.Result().Cookies(); len(cleared) != 1 || cleared[0].MaxAge != -1 {
			t.Fatalf("%s: the cookie must be cleared, got %+v", name, cleared)
		}
	}
	if len(f.graph.calls) != 0 {
		t.Fatalf("no provider call may happen, got %q", f.graph.calls)
	}
}

// inactiveUserStore reports every user as deactivated.
type inactiveUserStore struct{ database.Store }

func (s inactiveUserStore) GetUserByID(ctx context.Context, id string) (*domain.User, error) {
	user, err := s.Store.GetUserByID(ctx, id)
	if err != nil || user == nil {
		return user, err
	}
	off := *user
	off.IsActive = false
	return &off, nil
}

func TestConnectCallbackRefusesADeactivatedUser(t *testing.T) {
	f := newConnectFixture(t, &connectGraph{})
	state, cookie := f.start(t)
	f.s.store = inactiveUserStore{f.s.store}
	rec := f.callback("code=c&state="+url.QueryEscape(state), cookie)
	if rec.Code != 403 || rec.Body.String() != "OAuth workspace access revoked\n" || len(f.graph.calls) != 0 {
		t.Fatalf("got %d %q and Graph calls %q", rec.Code, rec.Body.String(), f.graph.calls)
	}
}
