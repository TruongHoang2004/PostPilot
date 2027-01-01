package youtube

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/platform/youtube/youtubetest"
)

var app = domain.OAuthApp{ClientID: "client", ClientSecret: "app-secret", RedirectURI: "https://postpilot.example/api/v1/auth/youtube/callback"}

func TestNew(t *testing.T) {
	good := Config{UploadsPerWorkspace: 20, MaxVideoBytes: 1}
	if a, err := New(good); err != nil || a.cfg.APIBaseURL != "https://www.googleapis.com" || a.cfg.OAuthBaseURL != "https://oauth2.googleapis.com" || a.stall != 90*time.Second || a.reply != 20*time.Second {
		t.Fatalf("%+v, %v", a, err)
	}
	for name, change := range map[string]func(*Config){
		"API without security":   func(c *Config) { c.APIBaseURL = "http://www.googleapis.com" },
		"token without security": func(c *Config) { c.OAuthBaseURL = "http://oauth2.googleapis.com" },
		"no share":               func(c *Config) { c.UploadsPerWorkspace = 0 },
		"no size":                func(c *Config) { c.MaxVideoBytes = 0 },
	} {
		cfg := good
		change(&cfg)
		if _, err := New(cfg); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestRegistration(t *testing.T) {
	a, _ := New(Config{UploadsPerWorkspace: 20, MaxVideoBytes: 1})
	registry, err := domain.NewPublisherRegistry(a)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(registry.Platforms())
	if want := `[{"platform":"YOUTUBE","display_name":"YouTube","account_noun":"Kênh","media_types":["VIDEO","REEL"],"comments":false,"own_media_only":true}]`; string(got) != want {
		t.Fatalf("got %s", got)
	}
	// What only the worker and the API read: an upload has a queue of its own, and the account is looked at before each one.
	if d := a.Describe(); !d.SendsFiles || !d.AccountMoves || !d.HasLimits {
		t.Fatalf("%+v", d)
	}
}

// The access token and the video go to an upload address: it has to be one of Google's.
func TestTrustedAddresses(t *testing.T) {
	a, _ := New(Config{UploadsPerWorkspace: 20, MaxVideoBytes: 1})
	u := &upload{Adapter: a}
	for address, want := range map[string]bool{
		"https://www.googleapis.com/upload/youtube/v3/videos?upload_id=1": true,
		"https://youtube.googleapis.com/upload?upload_id=1":               true,
		"http://www.googleapis.com/upload?upload_id=1":                    false,
		"http://youtube.googleapis.com/upload?upload_id=1":                false,
		"https://evilgoogleapis.com/upload":                               false,
		"https://www.googleapis.com.evil.example/upload":                  false,
		"https://www.googleapis.com@evil.example/upload":                  false,
		"https://user:pass@www.googleapis.com/upload":                     false,
		"https://evil.example/.googleapis.com":                            false,
		"//www.googleapis.com/upload":                                     false,
		"/upload":                                                         false,
		"":                                                                false,
	} {
		if got := u.trusted(address); got != want {
			t.Errorf("%q: %t", address, got)
		}
	}
}

// An absurd number must not become a moment in the past or a wait that has ended.
func TestAbsurdTimes(t *testing.T) {
	now := time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC)
	if at := (tokenAnswer{}).expiry(now, math.MaxInt64); !at.After(now) {
		t.Errorf("expires at %v", at)
	}
	if wait := retryAfter(http.Header{"Retry-After": {strconv.Itoa(math.MaxInt64)}}, now); wait != 7*24*time.Hour {
		t.Errorf("wait %v", wait)
	}
}

func TestQuotaDay(t *testing.T) {
	a, _ := New(Config{UploadsPerWorkspace: 20, MaxVideoBytes: 1})
	for now, want := range map[string][2]string{
		"2026-12-25T07:59:59Z": {"2026-12-24", "2026-12-25T08:00:00Z"},
		"2026-12-25T08:00:00Z": {"2026-12-25", "2026-12-26T08:00:00Z"},
		"2026-07-01T06:59:59Z": {"2026-06-30", "2026-07-01T07:00:00Z"},
		"2027-03-14T09:00:00Z": {"2027-03-14", "2027-03-15T07:00:00Z"}, // the day has 23 hours
		"2026-11-01T08:00:00Z": {"2026-11-01", "2026-11-02T08:00:00Z"}, // the day has 25 hours
	} {
		at, _ := time.Parse(time.RFC3339, now)
		if n, day, ends := a.WorkspaceShare(at); n != 20 || day != want[0] || ends.UTC().Format(time.RFC3339) != want[1] {
			t.Errorf("%s: %d, %s until %s", now, n, day, ends.UTC().Format(time.RFC3339))
		}
	}
}

func TestOptions(t *testing.T) {
	a, _ := New(Config{UploadsPerWorkspace: 20, MaxVideoBytes: 1})
	for raw, want := range map[string]string{
		``:     `{}`,
		`null`: `{}`,
		`{}`:   `{}`,
		`{"title":"  Một\t tiêu đề\u0000 \n","privacy":"public","made_for_kids":false,"synthetic_media":false}`: `{"title":"Một tiêu đề","privacy":"public","made_for_kids":false}`,
		`{"made_for_kids":true,"synthetic_media":true}`:                                                         `{"made_for_kids":true,"synthetic_media":true}`,
		`{"title":"` + strings.Repeat("ế", 100) + `"}`:                                                          `{"title":"` + strings.Repeat("ế", 100) + `"}`,
	} {
		got, err := a.NormalizeOptions(json.RawMessage(raw))
		if err != nil || string(got) != want {
			t.Errorf("%s: %s, %v", raw, got, err)
			continue
		}
		if again, err := a.NormalizeOptions(got); err != nil || string(again) != want {
			t.Errorf("normalised twice: %s, %v", again, err)
		}
	}
	for raw, want := range map[string]string{
		`{"title":"` + strings.Repeat("ế", 101) + `"}`: "title must be at most 100 characters",
		`{"title":"` + strings.Repeat("😀", 51) + `"}`:  "title must be at most 100 characters",
		`{"title":"a<b"}`:        "title cannot contain < or >",
		`{"title":"a>b"}`:        "title cannot contain < or >",
		`{"privacy":"PUBLIC"}`:   "privacy must be public, unlisted or private",
		`{"made_for_kids":"no"}`: "made_for_kids has the wrong type",
		`{"title":7}`:            "title has the wrong type",
		`{"category":"22"}`:      `unknown field "category"`,
		`[]`:                     "must be a JSON object",
		`{} {}`:                  "must be one JSON object",
		`{"title":`:              "not valid JSON",
		`{"title":"` + strings.Repeat("a", 16<<10) + `"}`: "larger than 16 KiB",
	} {
		if got, err := a.NormalizeOptions(json.RawMessage(raw)); err == nil || err.Error() != "YouTube options: "+want {
			t.Errorf("%.40s: %s, %v", raw, got, err)
		}
	}
}

func TestCheckPost(t *testing.T) {
	a, _ := New(Config{UploadsPerWorkspace: 20, MaxVideoBytes: 1})
	video := domain.MediaAsset{MimeType: "video/mp4"}
	const complete = `{"title":"a","privacy":"public","made_for_kids":false}`
	for name, tc := range map[string]struct {
		draft domain.PostDraft
		want  string
	}{
		"complete":          {domain.PostDraft{Content: strings.Repeat("a", 5000), Media: []domain.MediaAsset{video}, Options: json.RawMessage(complete)}, ""},
		"no text":           {domain.PostDraft{Media: []domain.MediaAsset{video}, Options: json.RawMessage(complete)}, ""},
		"no options":        {domain.PostDraft{Media: []domain.MediaAsset{video}}, "YouTube needs a title (platform_options.YOUTUBE.title)"},
		"title of spaces":   {domain.PostDraft{Media: []domain.MediaAsset{video}, Options: json.RawMessage(`{"title":" \n","privacy":"public","made_for_kids":false}`)}, "YouTube needs a title (platform_options.YOUTUBE.title)"},
		"no privacy":        {domain.PostDraft{Media: []domain.MediaAsset{video}, Options: json.RawMessage(`{"title":"a","made_for_kids":false}`)}, "YouTube needs a privacy: public, unlisted or private (platform_options.YOUTUBE.privacy)"},
		"kids not answered": {domain.PostDraft{Media: []domain.MediaAsset{video}, Options: json.RawMessage(`{"title":"a","privacy":"public"}`)}, "YouTube needs to know whether the video is made for kids (platform_options.YOUTUBE.made_for_kids)"},
		"link":              {domain.PostDraft{LinkURL: "https://a.example", Media: []domain.MediaAsset{video}, Options: json.RawMessage(complete)}, "YouTube takes no separate link; put it into the text"},
		"long text":         {domain.PostDraft{Content: strings.Repeat("ế", 1667), Media: []domain.MediaAsset{video}, Options: json.RawMessage(complete)}, "the text is too long for YouTube: at most 5000 bytes"},
		"angle bracket":     {domain.PostDraft{Content: "1 < 2", Media: []domain.MediaAsset{video}, Options: json.RawMessage(complete)}, "the text cannot contain < or > on YouTube"},
		"the other one":     {domain.PostDraft{Content: "2 > 1", Media: []domain.MediaAsset{video}, Options: json.RawMessage(complete)}, "the text cannot contain < or > on YouTube"},
		"no file":           {domain.PostDraft{Options: json.RawMessage(complete)}, "YouTube takes exactly one video, without a cover"},
		"cover":             {domain.PostDraft{Media: []domain.MediaAsset{video, {MimeType: "image/png"}}, Options: json.RawMessage(complete)}, "YouTube takes exactly one video, without a cover"},
		"image":             {domain.PostDraft{Media: []domain.MediaAsset{{MimeType: "image/png"}}, Options: json.RawMessage(complete)}, "YouTube takes video files only"},
		"wrong options":     {domain.PostDraft{Media: []domain.MediaAsset{video}, Options: json.RawMessage(`{"x":1}`)}, `YouTube options: unknown field "x"`},
	} {
		if err := a.CheckPost(tc.draft); (err == nil) != (tc.want == "") || err != nil && err.Error() != tc.want {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestAuthURL(t *testing.T) {
	a, _ := New(Config{UploadsPerWorkspace: 20, MaxVideoBytes: 1})
	page, query := queryOf(t, a.AuthURL(app, domain.AuthRequest{State: "s&1", CodeChallenge: "challenge"}))
	want := map[string][]string{"client_id": {"client"}, "redirect_uri": {app.RedirectURI}, "response_type": {"code"},
		"scope":       {"https://www.googleapis.com/auth/youtube.upload https://www.googleapis.com/auth/youtube.readonly"},
		"access_type": {"offline"}, "prompt": {"consent"}, "state": {"s&1"}, "code_challenge": {"challenge"}, "code_challenge_method": {"S256"}}
	if page != "https://accounts.google.com/o/oauth2/v2/auth" || !reflect.DeepEqual(map[string][]string(query), want) {
		t.Fatalf("%s %v", page, query)
	}
}

// google answers the token address and the question for the channel.
type google struct {
	mu     sync.Mutex
	status int
	answer string
	form   map[string][]string
	path   string
}

// reply sets what is answered from now on. 0: the connection breaks.
func (g *google) reply(status int, answer string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.status, g.answer = status, answer
}

// asked returns the last call.
func (g *google) asked() (path string, form map[string][]string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.path, g.form
}

func newGoogle(t *testing.T) (*google, *Adapter) {
	t.Helper()
	g := &google{status: 200}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.path = r.Method + " " + r.URL.RequestURI()
		if r.Method == http.MethodPost {
			_ = r.ParseForm()
			g.form = r.PostForm
		} else if r.Header.Get("Authorization") != "Bearer "+accessToken {
			t.Errorf("authorization %q", r.Header.Get("Authorization"))
		}
		if g.status == 0 {
			panic(http.ErrAbortHandler) // the connection breaks
		}
		w.WriteHeader(g.status)
		_, _ = io.WriteString(w, g.answer)
	}))
	t.Cleanup(server.Close)
	a, err := New(Config{UploadsPerWorkspace: 20, MaxVideoBytes: 1, APIBaseURL: server.URL, OAuthBaseURL: server.URL + "/"})
	if err != nil {
		t.Fatal(err)
	}
	a.now = func() time.Time { return time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC) }
	return g, a
}

const bothScopes = `"scope":"https://www.googleapis.com/auth/youtube.readonly https://www.googleapis.com/auth/youtube.upload"`

func TestExchange(t *testing.T) {
	g, a := newGoogle(t)
	g.reply(200, `{"access_token":"`+accessToken+`","refresh_token":"1//refresh","expires_in":3599,"refresh_token_expires_in":604799,`+bothScopes+`,"token_type":"Bearer"}`)
	grant, err := a.Exchange(t.Context(), app, "the-code", "verifier")
	now := a.now()
	if want := (domain.ConnectGrant{AccessToken: accessToken, RefreshToken: "1//refresh", ExpiresAt: now.Add(3599 * time.Second), RefreshExpiresAt: now.Add(604799 * time.Second)}); err != nil || *grant != want {
		t.Fatalf("%+v, %v", grant, err)
	}
	path, form := g.asked()
	if want := map[string][]string{"grant_type": {"authorization_code"}, "client_id": {"client"}, "client_secret": {"app-secret"}, "redirect_uri": {app.RedirectURI},
		"code": {"the-code"}, "code_verifier": {"verifier"}}; !reflect.DeepEqual(form, want) || path != "POST /token" {
		t.Fatalf("%s %v", path, form)
	}
	const refused, incomplete = "YouTube chưa chấp nhận kết nối. Thử lại.", "Google chưa cấp đủ quyền YouTube. Kết nối lại và chọn mọi quyền."
	for name, tc := range map[string]struct {
		status int
		answer string
		want   string
	}{
		"nothing that lasts": {200, `{"access_token":"a",` + bothScopes + `}`, "Google chưa cấp quyền lâu dài. Kết nối lại."},
		"upload not allowed": {200, `{"access_token":"a","refresh_token":"b","scope":"https://www.googleapis.com/auth/youtube.readonly"}`, incomplete},
		"read not allowed":   {200, `{"access_token":"a","refresh_token":"b","scope":"https://www.googleapis.com/auth/youtube.upload"}`, incomplete},
		"nothing allowed":    {200, `{"access_token":"a","refresh_token":"b"}`, incomplete},
		"code used up":       {400, `{"error":"invalid_grant","error_description":"secret the-code"}`, refused},
		"no token":           {200, `{"refresh_token":"b",` + bothScopes + `}`, refused},
		"not readable":       {200, `<html>`, refused},
		"no answer":          {0, ``, refused},
	} {
		g.reply(tc.status, tc.answer)
		_, err := a.Exchange(t.Context(), app, "the-code", "verifier")
		var shown *domain.ConnectError
		if !errors.As(err, &shown) || shown.Message != tc.want {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestListAccounts(t *testing.T) {
	g, a := newGoogle(t)
	g.reply(200, `{"items":[{"id":"UC123","snippet":{"title":" Kênh\nBếp "}}]}`)
	grant := domain.ConnectGrant{AccessToken: accessToken, RefreshToken: "1//refresh", ExpiresAt: a.now().Add(time.Hour)}
	listing, err := a.ListAccounts(t.Context(), app, grant)
	want := &domain.ConnectListing{AccountID: "UC123", AccountName: "Kênh Bếp", Accounts: []domain.ConnectableAccount{{ExternalID: "UC123", Name: "Kênh Bếp",
		AccessToken: accessToken, RefreshToken: "1//refresh", ExpiresAt: grant.ExpiresAt}}}
	if path, _ := g.asked(); err != nil || !reflect.DeepEqual(listing, want) || path != "GET /youtube/v3/channels?part=snippet&mine=true" {
		t.Fatalf("%+v, %v, %s", listing, err, path)
	}
	const unread = "Chưa đọc được kênh YouTube. Thử lại."
	for name, tc := range map[string]struct {
		status int
		answer string
		want   string
	}{
		"no channel":   {200, `{"items":[]}`, "Tài khoản Google này chưa có kênh YouTube."},
		"no sign-up":   {401, youtubetest.Refusal(401, "youtubeSignupRequired").Body, "Tài khoản Google này chưa có kênh YouTube."},
		"not enabled":  {403, youtubetest.Refusal(403, "accessNotConfigured").Body, "Ứng dụng Google của PostPilot chưa bật YouTube Data API."},
		"refused":      {403, `{}`, unread},
		"not readable": {200, `<html>`, unread},
		"no answer":    {0, ``, unread},
	} {
		g.reply(tc.status, tc.answer)
		_, err := a.ListAccounts(t.Context(), app, grant)
		var shown *domain.ConnectError
		if !errors.As(err, &shown) || shown.Message != tc.want {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestRefusedConsent(t *testing.T) {
	_, a := newGoogle(t)
	for code, want := range map[string]string{
		"access_denied":         "Bạn chưa cấp quyền cho PostPilot.",
		"admin_policy_enforced": "YouTube chưa chấp nhận kết nối. Thử lại.",
		"<b>call us</b>":        "YouTube chưa chấp nhận kết nối. Thử lại.",
	} {
		if got := a.ExplainRefusal(code); got != want {
			t.Errorf("%s: %s", code, got)
		}
	}
}

func TestRefresh(t *testing.T) {
	g, a := newGoogle(t)
	g.reply(200, `{"access_token":"new","expires_in":3599,`+bothScopes+`}`)
	grant, err := a.Refresh(t.Context(), app, "1//refresh")
	if want := (domain.TokenGrant{AccessToken: "new", ExpiresAt: a.now().Add(3599 * time.Second)}); err != nil || *grant != want {
		t.Fatalf("%+v, %v", grant, err)
	}
	_, form := g.asked()
	if want := map[string][]string{"grant_type": {"refresh_token"}, "client_id": {"client"}, "client_secret": {"app-secret"}, "refresh_token": {"1//refresh"}}; !reflect.DeepEqual(form, want) {
		t.Fatalf("%v", form)
	}
	for name, tc := range map[string]struct {
		status   int
		answer   string
		rejected bool
	}{
		"revoked":          {400, `{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`, true},
		"wrong app secret": {401, `{"error":"invalid_client"}`, false},
		"down":             {503, `{"error":"1//refresh"}`, false},
		"not readable":     {200, `<html>`, false},
		"no answer":        {0, ``, false},
	} {
		g.reply(tc.status, tc.answer)
		if _, err := a.Refresh(t.Context(), app, "1//refresh"); err == nil || errors.Is(err, domain.ErrRefreshRejected) != tc.rejected || strings.Contains(err.Error(), "1//") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestRevoke(t *testing.T) {
	g, a := newGoogle(t)
	for name, tc := range map[string]struct {
		status int
		answer string
		done   bool
	}{
		"revoked":      {200, `{}`, true},
		"gone already": {400, `{"error":"invalid_token","error_description":"Token expired or revoked"}`, true},
		"refused":      {400, `{"error":"invalid_request","error_description":"1//refresh"}`, false},
		"down":         {503, `1//refresh`, false},
		"no answer":    {0, ``, false},
	} {
		g.reply(tc.status, tc.answer)
		err := a.Revoke(t.Context(), app, domain.TokenGrant{AccessToken: "ya29.old", RefreshToken: "1//refresh"})
		if (err == nil) != tc.done || err != nil && strings.Contains(err.Error(), "1//") {
			t.Errorf("%s: %v", name, err)
		}
		if path, form := g.asked(); path != "POST /revoke" || !reflect.DeepEqual(form, map[string][]string{"token": {"1//refresh"}}) {
			t.Fatalf("%s: %s %v", name, path, form)
		}
	}
}

func TestVerifyToken(t *testing.T) {
	g, a := newGoogle(t)
	g.reply(200, `{"items":[{"id":"UC123","snippet":{"title":"Kênh Bếp"}}]}`)
	health, err := a.VerifyToken(t.Context(), accessToken)
	if err != nil || !health.IsValid || health.AccountID != "UC123" || health.AccountName != "Kênh Bếp" || len(health.Scopes) != 2 || !health.Info.IsValid {
		t.Fatalf("%+v, %v", health, err)
	}
	y, moving := newFakeYouTube(t)
	y.Move("UC999")
	if health, err := moving.VerifyToken(t.Context(), accessToken); err != nil || health.AccountID != "UC999" {
		t.Fatalf("on another channel: %+v, %v", health, err)
	}
	g.reply(200, `{"items":[]}`) // no channel: nothing says that the connection works, or that it is lost
	health, err = a.VerifyToken(t.Context(), accessToken)
	if e, ok := asAPIError(err); health != nil || !ok || e.token || e.OperatorText() != "tài khoản Google này chưa có kênh YouTube" {
		t.Fatalf("no channel: %+v, %v", health, err)
	}
	g.reply(401, youtubetest.Refusal(401, "authError").Body)
	if health, err := a.VerifyToken(t.Context(), accessToken); err != nil || health.IsValid {
		t.Fatalf("%+v, %v", health, err)
	}
	for _, status := range []int{403, 500, 0} { // says nothing about the token
		g.reply(status, "")
		if health, err := a.VerifyToken(t.Context(), accessToken); err == nil || strings.Contains(fmt.Sprint(err), "http://") {
			t.Fatalf("%d: %+v, %v", status, health, err)
		}
	}
}
