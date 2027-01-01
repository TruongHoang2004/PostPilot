package tiktok

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/platform/tiktok/tiktoktest"
)

var app = domain.OAuthApp{ClientID: "client", ClientSecret: "app-secret", RedirectURI: "https://postpilot.example/api/v1/auth/tiktok/callback"}

type fault = tiktoktest.Fault

func newFakeTikTok(t *testing.T) (*tiktoktest.Server, *Adapter) {
	t.Helper()
	server := tiktoktest.New(t)
	a, err := New(server.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	return server, a
}

func TestNew(t *testing.T) {
	if a, err := New(""); err != nil || a.base != "https://open.tiktokapis.com" {
		t.Fatalf("%+v, %v", a, err)
	}
	for _, address := range []string{"http://open.tiktokapis.com", "open.tiktokapis.com", "https://user:pass@open.tiktokapis.com"} {
		if _, err := New(address); err == nil || strings.Contains(err.Error(), "pass") {
			t.Errorf("%s: %v", address, err)
		}
	}
}

func TestRegistration(t *testing.T) {
	a, _ := New("")
	registry, err := domain.NewPublisherRegistry(a)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(registry.Platforms())
	if want := `[{"platform":"TIKTOK","display_name":"TikTok","account_noun":"Tài khoản","media_types":["VIDEO","REEL"],"comments":false,"own_media_only":true}]`; string(got) != want {
		t.Fatalf("got %s", got)
	}
	if d := a.Describe(); d.SendsFiles || d.AccountMoves || !d.HasLimits {
		t.Fatalf("%+v", d)
	}
}

func TestOptions(t *testing.T) {
	a, _ := New("")
	for _, raw := range []string{``, `null`, `{}`, `{"mode":""}`, `{"mode":null}`, `{"mode":"inbox"}`} {
		got, err := a.NormalizeOptions(json.RawMessage(raw))
		if err != nil || string(got) != `{"mode":"inbox"}` || !a.OwnerPublishes(json.RawMessage(raw)) {
			t.Errorf("%s: %s, %v", raw, got, err)
		}
	}
	for raw, want := range map[string]string{
		`{"mode":"direct"}`:                   "mode must be inbox",
		`{"mode":"INBOX"}`:                    "mode must be inbox",
		`{"mode":1}`:                          "mode has the wrong type",
		`{"mode":"inbox","privacy":"public"}`: `unknown field "privacy"`,
		`[]`:                                  "must be a JSON object",
		`{"mode"`:                             "not valid JSON",
	} {
		if got, err := a.NormalizeOptions(json.RawMessage(raw)); err == nil || err.Error() != "TikTok options: "+want {
			t.Errorf("%s: %s, %v", raw, got, err)
		}
		if a.OwnerPublishes(json.RawMessage(raw)) {
			t.Errorf("%s: taken for the inbox", raw)
		}
	}
}

func TestCheckPost(t *testing.T) {
	a, _ := New("")
	video, picture := domain.MediaAsset{MimeType: "video/mp4"}, domain.MediaAsset{MimeType: "image/png"}
	for name, tc := range map[string]struct {
		draft domain.PostDraft
		want  string
	}{
		"complete":      {domain.PostDraft{Content: strings.Repeat("ế<>", 5000), Media: []domain.MediaAsset{video}, Options: json.RawMessage(`{"mode":"inbox"}`)}, ""},
		"no options":    {domain.PostDraft{Media: []domain.MediaAsset{video}}, ""},
		"wrong options": {domain.PostDraft{Media: []domain.MediaAsset{video}, Options: json.RawMessage(`{"mode":"direct"}`)}, "TikTok options: mode must be inbox"},
		"link":          {domain.PostDraft{LinkURL: "https://a.example", Media: []domain.MediaAsset{video}}, "TikTok takes no link"},
		"no file":       {domain.PostDraft{}, "TikTok takes exactly one video, without a cover"},
		"cover":         {domain.PostDraft{Media: []domain.MediaAsset{video, picture}}, "TikTok takes exactly one video, without a cover"},
		"image":         {domain.PostDraft{Media: []domain.MediaAsset{picture}}, "TikTok takes video files only"},
	} {
		if err := a.CheckPost(tc.draft); (err == nil) != (tc.want == "") || err != nil && err.Error() != tc.want {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestAuthURL(t *testing.T) {
	a, _ := New("")
	page, raw, _ := strings.Cut(a.AuthURL(app, domain.AuthRequest{State: "s&1", CodeChallenge: "challenge"}), "?")
	query, err := url.ParseQuery(raw)
	want := url.Values{"client_key": {"client"}, "redirect_uri": {app.RedirectURI}, "response_type": {"code"}, "scope": {"user.info.basic,video.upload"},
		"state": {"s&1"}, "disable_auto_auth": {"1"}}
	if err != nil || page != "https://www.tiktok.com/v2/auth/authorize/" || !reflect.DeepEqual(query, want) {
		t.Fatalf("%s %v, %v", page, query, err)
	}
}

func TestConnect(t *testing.T) {
	server, a := newFakeTikTok(t)
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return now }
	grant, err := a.Exchange(t.Context(), app, tiktoktest.Code, "ignored")
	if want := (domain.ConnectGrant{AccessToken: tiktoktest.AccessToken + "-1", RefreshToken: tiktoktest.RefreshToken + "-1", ExpiresAt: now.Add(2 * time.Hour), RefreshExpiresAt: now.Add(180 * 24 * time.Hour)}); err != nil || *grant != want {
		t.Fatalf("%+v, %v", grant, err)
	}
	listing, err := a.ListAccounts(t.Context(), app, *grant)
	want := &domain.ConnectListing{AccountID: tiktoktest.Account, AccountName: "Bếp Nhà", Accounts: []domain.ConnectableAccount{{ExternalID: tiktoktest.Account, Name: "Bếp Nhà",
		AccessToken: grant.AccessToken, RefreshToken: grant.RefreshToken, ExpiresAt: grant.ExpiresAt, RefreshExpiresAt: grant.RefreshExpiresAt}}}
	if err != nil || !reflect.DeepEqual(listing, want) {
		t.Fatalf("%+v, %v", listing, err)
	}

	const refused, incomplete, unread = "TikTok chưa chấp nhận kết nối. Thử lại.", "Bạn chưa cấp đủ quyền TikTok. Kết nối lại và chọn mọi quyền.", "Chưa đọc được tài khoản TikTok. Thử lại."
	for name, tc := range map[string]struct {
		code   string
		change func(*tiktoktest.Server)
		want   string
	}{
		"code used up":              {code: "another", want: refused},
		"code used up, HTTP 200":    {code: "another", change: (*tiktoktest.Server).Quiet, want: refused},
		"refused, with a token":     {change: on("TOKEN", &fault{Status: 200, Body: `{"error":"invalid_request","access_token":"a","refresh_token":"r","scope":"user.info.basic,video.upload"}`}), want: refused},
		"videos not allowed":        {change: func(s *tiktoktest.Server) { s.Grant("user.info.basic") }, want: incomplete},
		"the account's name denied": {change: func(s *tiktoktest.Server) { s.Grant("video.upload") }, want: incomplete},
		"nothing that lasts":        {change: on("TOKEN", &fault{Status: 200, Body: `{"access_token":"a","scope":"user.info.basic,video.upload"}`}), want: "TikTok chưa cấp quyền lâu dài. Kết nối lại."},
		"not readable":              {change: on("TOKEN", &fault{Status: 200, Body: `<html>`}), want: refused},
		"no answer":                 {change: on("TOKEN", &fault{}), want: refused},
		"a failure with tokens":     {change: on("TOKEN", &fault{Status: 500, Body: `{"access_token":"a","refresh_token":"r","scope":"user.info.basic,video.upload"}`}), want: refused},
		"account: refused":          {change: on("ACCOUNT", tiktoktest.Refusal(500, "internal_error")), want: unread},
		"account: no id":            {change: on("ACCOUNT", &fault{Status: 200, Body: `{"data":{"user":{}},"error":{"code":"ok"}}`}), want: unread},
		"account: not readable":     {change: on("ACCOUNT", &fault{Status: 200, Body: `{"data":[],"error":{"code":"ok"}}`}), want: unread},
		"account: no answer":        {change: on("ACCOUNT", &fault{}), want: unread},
		"account: a failure":        {change: on("ACCOUNT", &fault{Status: 500, Body: `{"data":{"user":{"open_id":"a"}},"error":{"code":"ok"}}`}), want: unread},
	} {
		t.Run(name, func(t *testing.T) {
			server, a := newFakeTikTok(t)
			if tc.change != nil {
				tc.change(server)
			}
			if tc.code == "" {
				tc.code = tiktoktest.Code
			}
			grant, err := a.Exchange(t.Context(), app, tc.code, "")
			if err == nil {
				_, err = a.ListAccounts(t.Context(), app, *grant)
			}
			var shown *domain.ConnectError
			if !errors.As(err, &shown) || shown.Message != tc.want {
				t.Fatalf("%v", err)
			}
		})
	}
	if got, want := server.Calls(), []string{"TOKEN", "ACCOUNT"}; !slices.Equal(got, want) {
		t.Fatalf("calls %q", got)
	}

	for code, want := range map[string]string{"access_denied": "Bạn chưa cấp quyền cho PostPilot.", "server_error": refused, "<b>call us</b>": refused} {
		if got := a.ExplainRefusal(code); got != want {
			t.Errorf("%s: %s", code, got)
		}
	}
}

// Lifetimes TikTok leaves out, or that no clock can hold. What is not known must not look like the past.
func TestAbsurdTimes(t *testing.T) {
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	for seconds, want := range map[string]time.Time{"0": {}, "-1": {}, "60": now.Add(time.Minute), "9223372036854775807": now.Add(10 * 365 * 24 * time.Hour)} {
		server, a := newFakeTikTok(t)
		a.now = func() time.Time { return now }
		on("TOKEN", &fault{Status: 200, Body: fmt.Sprintf(`{"access_token":"a","refresh_token":"r","scope":"user.info.basic video.upload","expires_in":%[1]s,"refresh_expires_in":%[1]s}`, seconds)})(server)
		grant, err := a.Exchange(t.Context(), app, tiktoktest.Code, "")
		if err != nil || !grant.ExpiresAt.Equal(want) || !grant.RefreshExpiresAt.Equal(want) {
			t.Errorf("connected for %s seconds: %+v, %v", seconds, grant, err)
		}
		renewed, err := a.Refresh(t.Context(), app, "r")
		if err != nil || !renewed.ExpiresAt.Equal(want) || !renewed.RefreshExpiresAt.Equal(want) {
			t.Errorf("renewed for %s seconds: %+v, %v", seconds, renewed, err)
		}
	}
}

// The name of an account is shown in lists and messages, so it is one line.
func TestNameOfAnAccount(t *testing.T) {
	server, a := newFakeTikTok(t)
	on("ACCOUNT", &fault{Status: 200, Body: `{"data":{"user":{"open_id":"a","display_name":" Bếp\n\u0007 Nhà "}},"error":{"code":"ok"}}`})(server)
	if health, err := a.VerifyToken(t.Context(), tiktoktest.AccessToken); err != nil || health.AccountName != "Bếp Nhà" {
		t.Fatalf("%+v, %v", health, err)
	}
}

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// The client itself waits for ever, so every call brings its own end. The start has more time than the others: giving up on
// it costs a person's time.
func TestEveryCallHasAnEnd(t *testing.T) {
	_, a := newFakeTikTok(t)
	left, real := map[string]time.Duration{}, a.http.Transport
	a.http.Transport = transport(func(r *http.Request) (*http.Response, error) {
		end, _ := r.Context().Deadline() // none: long ago
		left[r.URL.Path] = time.Until(end)
		return real.RoundTrip(r)
	})
	p := newPost(t, a)
	p.ask()
	p.ask()
	if _, err := a.VerifyToken(t.Context(), tiktoktest.AccessToken); err != nil {
		t.Fatal(err)
	}
	if err := a.Revoke(t.Context(), app, domain.TokenGrant{RefreshToken: tiktoktest.RefreshToken}); err != nil {
		t.Fatal(err)
	}
	want := map[string]time.Duration{"/v2/post/publish/inbox/video/init/": time.Minute, "/v2/post/publish/status/fetch/": 20 * time.Second,
		"/v2/user/info/": 20 * time.Second, "/v2/oauth/token/": 20 * time.Second, "/v2/oauth/revoke/": 20 * time.Second}
	for path, limit := range want {
		if got := left[path]; got > limit || got < limit-5*time.Second {
			t.Errorf("%s has %s, want %s", path, got, limit)
		}
	}
	if len(left) != len(want) {
		t.Errorf("calls %v", left)
	}
}

// on lets every call of a kind go wrong.
func on(kind string, f *fault) func(*tiktoktest.Server) {
	return func(s *tiktoktest.Server) {
		s.Break(func(call string, _ int) *fault {
			if call == kind {
				return f
			}
			return nil
		})
	}
}

func TestRefresh(t *testing.T) {
	server, a := newFakeTikTok(t)
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return now }
	server.Expire()
	first, err := a.Refresh(t.Context(), app, tiktoktest.RefreshToken)
	if err != nil || first.RefreshToken == "" || first.RefreshToken == tiktoktest.RefreshToken || !first.ExpiresAt.Equal(now.Add(2*time.Hour)) || !first.RefreshExpiresAt.Equal(now.Add(180*24*time.Hour)) {
		t.Fatalf("%+v, %v", first, err)
	}
	if health, err := a.VerifyToken(t.Context(), first.AccessToken); err != nil || !health.IsValid {
		t.Fatalf("the new token: %+v, %v", health, err)
	}
	for _, quiet := range []bool{false, true} {
		if quiet {
			server.Quiet()
		}
		if _, err := a.Refresh(t.Context(), app, tiktoktest.RefreshToken); !errors.Is(err, domain.ErrRefreshRejected) {
			t.Fatalf("a used refresh token, HTTP 200 %t: %v", quiet, err)
		}
	}
	for name, f := range map[string]*fault{
		"wrong app secret": {Status: 401, Body: `{"error":"invalid_client","error_description":"rft.a-refresh-token"}`},
		"down":             {Status: 503, Body: `rft.a-refresh-token`},
		"not readable":     {Status: 200, Body: `<html>`},
		"no token":         {Status: 200, Body: `{}`},
		"no answer":        {},
	} {
		on("TOKEN", f)(server)
		if _, err := a.Refresh(t.Context(), app, first.RefreshToken); err == nil || errors.Is(err, domain.ErrRefreshRejected) || strings.Contains(err.Error(), "rft.") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestRevoke(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*tiktoktest.Server)
		left   time.Duration // of the access token
		calls  []string
		done   bool
	}{
		"access token works":         {left: time.Hour, calls: []string{"REVOKE"}, done: true},
		"access token expired":       {left: -time.Second, calls: []string{"TOKEN", "REVOKE"}, done: true},
		"expired at TikTok only":     {change: (*tiktoktest.Server).Expire, left: time.Hour, calls: []string{"REVOKE", "TOKEN", "REVOKE"}, done: true},
		"the same, HTTP 200":         {change: func(s *tiktoktest.Server) { s.Expire(); s.Quiet() }, left: time.Hour, calls: []string{"REVOKE", "TOKEN", "REVOKE"}, done: true},
		"withdrawn in the app":       {change: (*tiktoktest.Server).Disconnect, left: time.Hour, calls: []string{"REVOKE", "TOKEN"}, done: true},
		"withdrawn and expired":      {change: (*tiktoktest.Server).Disconnect, left: -time.Hour, calls: []string{"TOKEN"}, done: true},
		"TikTok is down":             {change: on("REVOKE", &fault{Status: 503, Body: "act."}), left: time.Hour, calls: []string{"REVOKE", "TOKEN", "REVOKE"}},
		"no answer":                  {change: on("REVOKE", &fault{}), left: time.Hour, calls: []string{"REVOKE"}},
		"expired, and no new tokens": {change: on("TOKEN", &fault{Status: 500}), left: -time.Hour, calls: []string{"TOKEN"}},
		"an empty answer":            {change: on("REVOKE", &fault{Status: 200}), left: time.Hour, calls: []string{"REVOKE"}, done: true},
	} {
		t.Run(name, func(t *testing.T) {
			server, a := newFakeTikTok(t)
			if tc.change != nil {
				tc.change(server)
			}
			err := a.Revoke(t.Context(), app, domain.TokenGrant{AccessToken: tiktoktest.AccessToken, ExpiresAt: time.Now().Add(tc.left), RefreshToken: tiktoktest.RefreshToken})
			if (err == nil) != tc.done || strings.Contains(fmt.Sprint(err), "act.") || strings.Contains(fmt.Sprint(err), "http://") {
				t.Errorf("%v", err)
			}
			if got := server.Calls(); !slices.Equal(got, tc.calls) {
				t.Errorf("calls %q, want %q", got, tc.calls)
			}
		})
	}
}

func TestVerifyToken(t *testing.T) {
	server, a := newFakeTikTok(t)
	health, err := a.VerifyToken(t.Context(), tiktoktest.AccessToken)
	if err != nil || !health.IsValid || health.AccountID != tiktoktest.Account || health.AccountName != "Bếp Nhà" || !slices.Equal(health.Scopes, []string{"user.info.basic", "video.upload"}) || !health.Info.IsValid {
		t.Fatalf("%+v, %v", health, err)
	}
	for _, quiet := range []bool{false, true} {
		if quiet {
			server.Quiet()
		}
		if health, err := a.VerifyToken(t.Context(), "act.another"); err != nil || health.IsValid {
			t.Fatalf("HTTP 200 %t: %+v, %v", quiet, health, err)
		}
	}
	for name, f := range map[string]*fault{ // these say nothing about the token
		"too many calls": tiktoktest.Refusal(429, "rate_limit_exceeded"), "down": tiktoktest.Refusal(500, "internal_error"), "no permission": tiktoktest.Refusal(401, "scope_not_authorized"),
		"trouble with a word for the token": tiktoktest.Refusal(500, "access_token_invalid"), "HTTP 401 without a word": {Status: 401}, "no answer": {},
	} {
		on("ACCOUNT", f)(server)
		if health, err := a.VerifyToken(t.Context(), tiktoktest.AccessToken); err == nil || strings.Contains(err.Error(), "http://") || strings.Contains(err.Error(), "act.") {
			t.Errorf("%s: %+v, %v", name, health, err)
		}
	}
}
