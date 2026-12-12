package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/platform/facebook"
)

// fakeGraph answers the three Graph calls used by sign-in.
func fakeGraph(t *testing.T, id, name, email string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/oauth/access_token"):
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "user-token"})
		case strings.HasSuffix(r.URL.Path, "/me"):
			body := map[string]any{"id": id, "name": name}
			if email != "" {
				body["email"] = email
			}
			_ = json.NewEncoder(w).Encode(body)
		default:
			http.NotFound(w, r)
		}
	}))
}

func startSignIn(t *testing.T, s *Server, h http.Handler) (state string, cookie *http.Cookie) {
	t.Helper()
	s.cfg.FBAppID = "app"
	s.cfg.FBAppSecret = "secret"
	s.cfg.FrontendURL = "https://postpilot.example.com"
	s.cfg.FBRedirectURI = s.cfg.FrontendURL + "/api/v1/auth/facebook/callback"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/auth/facebook/signin", nil))
	if rec.Code != 200 {
		t.Fatalf("signin start: %d %s", rec.Code, rec.Body.String())
	}
	var data map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &data)
	login, _ := url.Parse(data["oauth_login_url"])
	if got := login.Query().Get("scope"); got != "public_profile,email" || login.Query().Has("config_id") {
		t.Fatalf("sign-in must request identity scopes only, got %q", got)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].HttpOnly || !cookies[0].Secure {
		t.Fatal("sign-in cookie missing protections")
	}
	return login.Query().Get("state"), cookies[0]
}

func callbackFB(h http.Handler, state string, cookie *http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", "/api/v1/auth/facebook/callback?code=c&state="+url.QueryEscape(state), nil)
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestFacebookSignInCreatesThenReusesAccount(t *testing.T) {
	s, h, store := setupTestServer(t)
	graph := fakeGraph(t, "fb-1", "Lan", "lan@fb.test")
	defer graph.Close()
	s.fbClient = facebook.NewClient(graph.URL, "v20.0")

	state, cookie := startSignIn(t, s, h)
	rec := callbackFB(h, state, cookie)
	loc := rec.Header().Get("Location")
	if rec.Code != http.StatusTemporaryRedirect || !strings.Contains(loc, "#fb_token=") {
		t.Fatalf("expected token fragment redirect, got %d %s", rec.Code, loc)
	}
	first, err := store.GetUserByIdentity(t.Context(), "facebook", "fb-1")
	if err != nil || first.Email != "lan@fb.test" {
		t.Fatalf("identity not linked: %v %+v", err, first)
	}

	state, cookie = startSignIn(t, s, h)
	callbackFB(h, state, cookie)
	second, _ := store.GetUserByIdentity(t.Context(), "facebook", "fb-1")
	if second.ID != first.ID {
		t.Fatal("second sign-in created a different user")
	}
	orgs, _ := store.ListUserOrganizations(t.Context(), first.ID)
	if len(orgs) != 1 {
		t.Fatalf("expected one workspace, got %d", len(orgs))
	}
}

func TestFacebookSignInWithoutEmailUsesPlaceholder(t *testing.T) {
	s, h, store := setupTestServer(t)
	graph := fakeGraph(t, "fb-2", "No Mail", "")
	defer graph.Close()
	s.fbClient = facebook.NewClient(graph.URL, "v20.0")
	state, cookie := startSignIn(t, s, h)
	callbackFB(h, state, cookie)
	u, err := store.GetUserByIdentity(t.Context(), "facebook", "fb-2")
	if err != nil || u.Email != "fb_fb-2@facebook.invalid" {
		t.Fatalf("placeholder email missing: %v %+v", err, u)
	}
}

func TestFacebookSignInNeverMergesIntoExistingEmail(t *testing.T) {
	s, h, store := setupTestServer(t)
	if _, _, err := store.RegisterAccount(t.Context(), &domain.User{Email: "owner@real.test", PasswordHash: "x", IsActive: true}, "Org"); err != nil {
		t.Fatal(err)
	}
	graph := fakeGraph(t, "fb-3", "Attacker", "OWNER@real.test")
	defer graph.Close()
	s.fbClient = facebook.NewClient(graph.URL, "v20.0")
	state, cookie := startSignIn(t, s, h)
	rec := callbackFB(h, state, cookie)
	if loc := rec.Header().Get("Location"); strings.Contains(loc, "fb_token") || !strings.Contains(loc, "oauth=error") {
		t.Fatalf("existing email must not be signed into: %s", loc)
	}
	if _, err := store.GetUserByIdentity(t.Context(), "facebook", "fb-3"); err == nil {
		t.Fatal("identity linked to an existing email")
	}
}

func TestFacebookSignInRequiresBrowserBinding(t *testing.T) {
	s, h, _ := setupTestServer(t)
	graph := fakeGraph(t, "fb-4", "X", "x@fb.test")
	defer graph.Close()
	s.fbClient = facebook.NewClient(graph.URL, "v20.0")
	state, cookie := startSignIn(t, s, h)
	if rec := callbackFB(h, state, nil); rec.Code != 403 {
		t.Fatalf("unbound callback accepted: %d", rec.Code)
	}
	other := *cookie
	other.Value = "forged"
	if rec := callbackFB(h, state, &other); rec.Code != 403 {
		t.Fatalf("mismatched cookie accepted: %d", rec.Code)
	}
}

func TestPasswordRegisterRejectsReservedFacebookDomain(t *testing.T) {
	_, h, _ := setupTestServer(t)
	req := httptest.NewRequest("POST", "/api/v1/auth/register", strings.NewReader(`{"email":"fb_1@facebook.invalid","password":"LongRealPassword123","full_name":"A"}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 400 {
		t.Fatalf("reserved domain accepted: %d", rec.Code)
	}
}

func registerPasswordUser(t *testing.T, h http.Handler, email string) (token, userID string) {
	t.Helper()
	req := httptest.NewRequest("POST", "/api/v1/auth/register", strings.NewReader(`{"email":"`+email+`","password":"LongRealPassword123","full_name":"P"}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 201 {
		t.Fatal(rec.Body.String())
	}
	var out struct {
		Token string      `json:"token"`
		User  domain.User `json:"user"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return out.Token, out.User.ID
}

func startLink(t *testing.T, s *Server, h http.Handler, token string) (string, *http.Cookie) {
	t.Helper()
	s.cfg.FBAppID, s.cfg.FBAppSecret = "app", "secret"
	s.cfg.FrontendURL = "https://postpilot.example.com"
	s.cfg.FBRedirectURI = s.cfg.FrontendURL + "/api/v1/auth/facebook/callback"
	req := httptest.NewRequest("GET", "/api/v1/auth/facebook/link", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("link start: %d %s", rec.Code, rec.Body.String())
	}
	var data map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &data)
	login, _ := url.Parse(data["oauth_login_url"])
	return login.Query().Get("state"), rec.Result().Cookies()[0]
}

func TestFacebookLinkAttachesIdentityToPasswordAccount(t *testing.T) {
	s, h, store := setupTestServer(t)
	graph := fakeGraph(t, "fb-10", "Lan", "other@fb.test")
	defer graph.Close()
	s.fbClient = facebook.NewClient(graph.URL, "v20.0")
	token, uid := registerPasswordUser(t, h, "pw@real.test")

	state, cookie := startLink(t, s, h, token)
	rec := callbackFB(h, state, cookie)
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "oauth=linked") {
		t.Fatalf("expected linked redirect, got %s", loc)
	}
	u, err := store.GetUserByIdentity(t.Context(), "facebook", "fb-10")
	if err != nil || u.ID != uid {
		t.Fatalf("identity not linked to the password account: %v", err)
	}

	// /auth/me reports it, and Facebook sign-in now lands in the same account.
	req := httptest.NewRequest("GET", "/api/v1/auth/me", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	me := httptest.NewRecorder()
	h.ServeHTTP(me, req)
	if !strings.Contains(me.Body.String(), `"facebook_linked":true`) {
		t.Fatalf("me must report linked: %s", me.Body.String())
	}
	state, cookie = startSignIn(t, s, h)
	rec = callbackFB(h, state, cookie)
	if !strings.Contains(rec.Header().Get("Location"), "#fb_token=") {
		t.Fatal("linked identity could not sign in")
	}
	if again, _ := store.GetUserByIdentity(t.Context(), "facebook", "fb-10"); again.ID != uid {
		t.Fatal("sign-in created a separate account")
	}
}

func TestFacebookLinkRefusesIdentityOwnedByAnotherUser(t *testing.T) {
	s, h, store := setupTestServer(t)
	graph := fakeGraph(t, "fb-11", "X", "x@fb.test")
	defer graph.Close()
	s.fbClient = facebook.NewClient(graph.URL, "v20.0")
	// fb-11 already owns a Facebook-created account.
	state, cookie := startSignIn(t, s, h)
	callbackFB(h, state, cookie)
	owner, _ := store.GetUserByIdentity(t.Context(), "facebook", "fb-11")

	token, uid := registerPasswordUser(t, h, "victim@real.test")
	state, cookie = startLink(t, s, h, token)
	rec := callbackFB(h, state, cookie)
	if !strings.Contains(rec.Header().Get("Location"), "oauth=error") {
		t.Fatal("stole an identity owned by another user")
	}
	if u, _ := store.GetUserByIdentity(t.Context(), "facebook", "fb-11"); u.ID != owner.ID || u.ID == uid {
		t.Fatal("identity moved")
	}
}

func TestFacebookLinkRequiresLoginAndBrowserBinding(t *testing.T) {
	s, h, _ := setupTestServer(t)
	graph := fakeGraph(t, "fb-12", "X", "x@fb.test")
	defer graph.Close()
	s.fbClient = facebook.NewClient(graph.URL, "v20.0")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/auth/facebook/link", nil))
	if rec.Code != 401 {
		t.Fatalf("unauthenticated link start allowed: %d", rec.Code)
	}
	token, _ := registerPasswordUser(t, h, "bind@real.test")
	state, _ := startLink(t, s, h, token)
	if rec := callbackFB(h, state, nil); rec.Code != 403 {
		t.Fatalf("unbound link callback accepted: %d", rec.Code)
	}
}

func TestFacebookLinkRejectsSecondDifferentAccount(t *testing.T) {
	s, h, _ := setupTestServer(t)
	token, _ := registerPasswordUser(t, h, "two@real.test")
	for i, id := range []string{"fb-20", "fb-21"} {
		graph := fakeGraph(t, id, "X", "")
		s.fbClient = facebook.NewClient(graph.URL, "v20.0")
		state, cookie := startLink(t, s, h, token)
		loc := callbackFB(h, state, cookie).Header().Get("Location")
		graph.Close()
		if i == 0 && !strings.Contains(loc, "oauth=linked") || i == 1 && !strings.Contains(loc, "oauth=error") {
			t.Fatalf("attempt %d unexpected: %s", i, loc)
		}
	}
}

func TestFacebookUnlinkKeepsPasswordLoginAndBlocksLockout(t *testing.T) {
	s, h, store := setupTestServer(t)
	graph := fakeGraph(t, "fb-30", "X", "")
	defer graph.Close()
	s.fbClient = facebook.NewClient(graph.URL, "v20.0")
	token, uid := registerPasswordUser(t, h, "unlink@real.test")
	state, cookie := startLink(t, s, h, token)
	callbackFB(h, state, cookie)

	del := httptest.NewRequest("DELETE", "/api/v1/auth/facebook/link", nil)
	del.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, del)
	if rec.Code != 200 {
		t.Fatalf("unlink: %d %s", rec.Code, rec.Body.String())
	}
	if has, _ := store.UserHasIdentity(t.Context(), uid, "facebook"); has {
		t.Fatal("identity still linked")
	}
	// The freed Facebook account can be linked again, and password login still works.
	state, cookie = startLink(t, s, h, token)
	if !strings.Contains(callbackFB(h, state, cookie).Header().Get("Location"), "oauth=linked") {
		t.Fatal("could not relink after unlink")
	}
	login := httptest.NewRecorder()
	h.ServeHTTP(login, httptest.NewRequest("POST", "/api/v1/auth/login", strings.NewReader(`{"email":"unlink@real.test","password":"LongRealPassword123"}`)))
	if login.Code != 200 {
		t.Fatalf("password login broke: %d", login.Code)
	}

	// A Facebook-only account (no password) must not be able to lock itself out.
	fbGraph := fakeGraph(t, "fb-31", "Only", "")
	defer fbGraph.Close()
	s.fbClient = facebook.NewClient(fbGraph.URL, "v20.0")
	state, cookie = startSignIn(t, s, h)
	loc := callbackFB(h, state, cookie).Header().Get("Location")
	tok := strings.TrimPrefix(strings.SplitN(loc, "&org=", 2)[0], strings.SplitN(loc, "#", 2)[0]+"#fb_token=")
	tok, _ = url.QueryUnescape(tok)
	req := httptest.NewRequest("DELETE", "/api/v1/auth/facebook/link", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	blocked := httptest.NewRecorder()
	h.ServeHTTP(blocked, req)
	if blocked.Code != 409 {
		t.Fatalf("passwordless unlink allowed: %d %s", blocked.Code, blocked.Body.String())
	}
}

func TestFacebookSignInUsesConfigIDInsteadOfScopeForBusinessApps(t *testing.T) {
	s, h, _ := setupTestServer(t)
	s.cfg.FBLoginConfigID = "cfg-123"
	s.cfg.FBAppID, s.cfg.FrontendURL = "app", "https://postpilot.example.com"
	s.cfg.FBRedirectURI = s.cfg.FrontendURL + "/api/v1/auth/facebook/callback"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/auth/facebook/signin", nil))
	var data map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &data)
	login, _ := url.Parse(data["oauth_login_url"])
	q := login.Query()
	if q.Get("config_id") != "cfg-123" || q.Get("override_default_response_type") != "true" || q.Has("scope") {
		t.Fatalf("business app URL must use config_id and no scope: %s", login.RawQuery)
	}
}
