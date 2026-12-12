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
	if got := login.Query().Get("scope"); got != "public_profile,email" {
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
