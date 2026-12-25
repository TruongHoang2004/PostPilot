package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/database"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/infra/redis"
	"github.com/TruongHoang2004/PostPilot/internal/platform/facebook"
)

func (p *expiringPlatform) Revoke(_ context.Context, _ domain.OAuthApp, held domain.TokenGrant) error {
	p.revoked = append(p.revoked, held)
	if p.onRevoke != nil {
		p.onRevoke()
	}
	return p.revokeErr
}

// started is a post of the channel that is being published.
func (f *expiringFixture) started(t *testing.T, ch *domain.Channel) *domain.Post {
	t.Helper()
	post, err := f.s.store.CreatePost(f.tenant(t), &domain.Post{ChannelID: ch.ID, Content: "x", MediaType: domain.MediaTypeNone, Status: domain.PostStatusQueued, ScheduledAt: time.Now(), MaxRetries: 3})
	if err != nil {
		t.Fatal(err)
	}
	if post, err = f.s.store.StartPost(f.tenant(t), post.ID, post.PublishRun, "run"); err != nil {
		t.Fatal(err)
	}
	return post
}

func (f *expiringFixture) delete(t *testing.T, id, query string) (int, string) {
	t.Helper()
	code, body := callAsOwner(t, f.s, f.h, http.MethodDelete, "/api/v1/channels/"+id+query)
	f.noSecrets(t, body)
	return code, body
}

// PostPilot gives up its access when such a channel is deleted, and asks first if posts are on their way.
func TestDeleteAChannelWithRenewableAccess(t *testing.T) {
	const (
		busy = `{"error":"posts of this channel are on their way to the platform; add ?abandon=true to delete the channel all the same","open_posts":1}`
		gone = `{"access_revoked":true,"channel_id":"CHANNEL","message":"Channel deleted successfully"}`
	)
	f := newExpiringFixture(t)
	ch := f.channel(t, "good", false)
	post := f.started(t, ch)
	for _, query := range []string{"", "?abandon=1", "?abandon="} {
		if code, body := f.delete(t, ch.ID, query); code != http.StatusConflict || body != busy {
			t.Fatalf("%q: %d %s", query, code, body)
		}
	}
	if len(f.channels(t)) != 1 || len(f.plat.revoked) != 0 {
		t.Fatalf("a refused deletion did something: %+v", f.plat.revoked)
	}

	f.plat.onRevoke = func() { // the process may not live until the platform has answered
		if logs, err := f.s.store.ListAuditLogs(f.tenant(t), domain.DefaultOrganizationID, 10); err != nil || len(logs) != 1 || !strings.Contains(f.logs.String(), `msg="Channel deleted"`) {
			t.Errorf("not recorded before the platform is asked: %+v, %v, %s", logs, err, f.logs)
		}
	}
	if code, body := f.delete(t, ch.ID, "?abandon=true"); code != http.StatusOK || body != strings.ReplaceAll(gone, "CHANNEL", ch.ID) {
		t.Fatalf("%d %s", code, body)
	}
	if len(f.channels(t)) != 0 {
		t.Fatal("the channel is still there")
	}
	if _, err := f.s.store.GetPostByID(f.tenant(t), post.ID); err == nil {
		t.Fatal("its post is still there")
	}
	if len(f.plat.revoked) != 1 || f.plat.revoked[0].AccessToken != "good" || f.plat.revoked[0].RefreshToken != "hush" || time.Until(f.plat.revoked[0].ExpiresAt) < 50*time.Minute {
		t.Fatalf("revoked %+v", f.plat.revoked)
	}
	logs, err := f.s.store.ListAuditLogs(f.tenant(t), domain.DefaultOrganizationID, 10)
	if err != nil || len(logs) != 1 || logs[0].Action != "CHANNEL_DELETE" || logs[0].EntityType != "CHANNEL" || logs[0].EntityID != ch.ID || logs[0].UserID == nil {
		t.Fatalf("audit %+v, %v", logs, err)
	}
	if details := string(logs[0].Details); details != `{"abandoned_posts":1,"name":"Studio One","platform":"TESTPLAT"}` {
		t.Fatalf("audit details %s", details)
	}
	if code, _ := f.delete(t, ch.ID, "?abandon=true"); code != http.StatusForbidden && code != http.StatusNotFound {
		t.Fatalf("deleted twice: %d", code)
	}
}

// Nothing keeps a channel that nobody publishes on, not even a platform that does not answer.
func TestDeleteAChannelWhoseAccessStays(t *testing.T) {
	for name, arrange := range map[string]func(*expiringFixture){
		"the platform does not confirm": func(f *expiringFixture) { f.plat.revokeErr = errProviderLeak },
		"no application":                func(f *expiringFixture) { f.app = false },
	} {
		t.Run(name, func(t *testing.T) {
			f := newExpiringFixture(t)
			ch := f.channel(t, "good", false)
			arrange(f)
			want := fmt.Sprintf(`{"access_revoked":false,"channel_id":%q,"message":"Channel deleted successfully"}`, ch.ID)
			if code, body := f.delete(t, ch.ID, ""); code != http.StatusOK || body != want || len(f.channels(t)) != 0 {
				t.Fatalf("%d %s", code, body)
			}
			if logs, _ := f.s.store.ListAuditLogs(f.tenant(t), domain.DefaultOrganizationID, 10); len(logs) != 0 {
				t.Fatalf("audit %+v", logs)
			}
		})
	}
}

// goneStore cannot remove a channel.
type goneStore struct {
	database.Store
	err error
}

func (s goneStore) RemoveChannel(context.Context, string, bool, time.Duration) (domain.ChannelCredential, int, error) {
	return domain.ChannelCredential{}, 0, s.err
}

func TestDeletionThatFails(t *testing.T) {
	usage := domain.RateLimitUsage{CallCount: 40}
	f := newExpiringFixture(t)
	ch := f.channel(t, "good", false)
	if err := f.s.redis.SaveChannelRateLimit(t.Context(), ch.RateLimitKey(), usage); err != nil {
		t.Fatal(err)
	}
	whole := f.s.store
	for err, want := range map[error]string{
		domain.ErrChannelNotFound:                       `404 {"error":"channel not found"}`,
		errors.New("deadlock while deleting s1 (hush)"): `500 {"error":"the channel could not be deleted; try again"}`,
	} {
		f.s.store = goneStore{whole, err}
		code, body := callAsOwner(t, f.s, f.h, http.MethodDelete, "/api/v1/channels/"+ch.ID)
		if got := fmt.Sprint(code, " ", body); got != want || len(f.plat.revoked) != 0 {
			t.Errorf("%v: %s, revoked %+v", err, got, f.plat.revoked)
		}
	}
	if got, _ := f.s.redis.GetChannelRateLimit(t.Context(), ch.RateLimitKey()); got != usage {
		t.Fatalf("what is known of the channel is gone: %+v", got)
	}
	f.s.store = whole
	f.logs.Reset() // the operators may read what the database has said
	if code, body := f.delete(t, ch.ID, ""); code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	if got, _ := f.s.redis.GetChannelRateLimit(t.Context(), ch.RateLimitKey()); got != (domain.RateLimitUsage{}) {
		t.Fatalf("left behind: %+v", got)
	}
}

// A Page is deleted as before: at once, with whatever is on its way.
func TestDeleteAPage(t *testing.T) {
	f := newExpiringFixture(t)
	page := facebookChannel(t, f.s, "")
	f.started(t, page)
	want := fmt.Sprintf(`{"channel_id":%q,"message":"Channel deleted successfully"}`, page.ID)
	if code, body := f.delete(t, page.ID, ""); code != http.StatusOK || body != want || len(f.channels(t)) != 0 || len(f.plat.revoked) != 0 {
		t.Fatalf("%d %s", code, body)
	}
}

// Nobody could revoke the access later: the browser that goes away in the middle changes nothing.
func TestAccessIsRevokedWithoutTheClient(t *testing.T) {
	f := newExpiringFixture(t)
	ch := f.channel(t, "good", false)
	f.started(t, ch)
	ctx, leave := context.WithCancel(t.Context())
	f.s.store = leavingStore{f.s.store, leave}
	serveTest(t, f.s, f.h, httptest.NewRecorder(), httptest.NewRequest(http.MethodDelete, "/api/v1/channels/"+ch.ID+"?abandon=true", nil).WithContext(ctx))
	if ctx.Err() == nil || len(f.channels(t)) != 0 || len(f.plat.revoked) != 1 {
		t.Fatalf("%d channels, revoked %+v", len(f.channels(t)), f.plat.revoked)
	}
	if logs, _ := f.s.store.ListAuditLogs(f.tenant(t), domain.DefaultOrganizationID, 10); len(logs) != 1 || logs[0].Action != "CHANNEL_DELETE" {
		t.Fatalf("audit %+v", logs)
	}
}

// leavingStore lets the client go away right after the channel has been removed.
type leavingStore struct {
	database.Store
	leave func()
}

func (s leavingStore) RemoveChannel(ctx context.Context, id string, abandon bool, wait time.Duration) (domain.ChannelCredential, int, error) {
	defer s.leave()
	return s.Store.RemoveChannel(ctx, id, abandon, wait)
}

func TestWhoMayCheckAndDeleteAChannel(t *testing.T) {
	for role, allowed := range map[string]bool{"OWNER": true, "ADMIN": true, "MANAGER": true, "APPROVER": false, "EDITOR": false, "VIEWER": false, "MEMBER": false} {
		f := newExpiringFixture(t)
		ch := f.channel(t, "good", false)
		asked := 0
		f.plat.onVerify = func() { asked++ }
		call := func(method, path string) int {
			req, rec := httptest.NewRequest(method, "/api/v1/channels/"+ch.ID+path, nil), httptest.NewRecorder()
			authenticateTestRole(t, f.s, req, role, "")
			f.h.ServeHTTP(rec, req)
			return rec.Code
		}
		want, times := http.StatusForbidden, 0
		if allowed {
			want, times = http.StatusOK, 1
		}
		if check, remove := call(http.MethodPost, "/verify-token"), call(http.MethodDelete, "?abandon=true"); check != want || remove != want ||
			asked != times || len(f.plat.revoked) != times || len(f.channels(t)) != 1-times {
			t.Errorf("%s: check %d, delete %d, %d questions, %d revoked, %d channels", role, check, remove, asked, len(f.plat.revoked), len(f.channels(t)))
		}
	}
}

// verify is what a person sees who has a channel checked.
func (f *expiringFixture) verify(t *testing.T, id string) map[string]any {
	t.Helper()
	code, body := callAsOwner(t, f.s, f.h, http.MethodPost, "/api/v1/channels/"+id+"/verify-token")
	var got map[string]any
	if err := json.Unmarshal([]byte(body), &got); err != nil || code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	return got
}

const cannotSay = "token verification unavailable; check connection and retry"

// A question without an answer has used up the turn. Until the next one nobody is told that all is well.
func TestCheckWithoutAnAnswer(t *testing.T) {
	for name, checked := range map[string]time.Duration{"never checked": 0, "checked a while ago": 11 * time.Minute} {
		f := newExpiringFixture(t)
		ch := f.channel(t, "good", false)
		if checked > 0 {
			if err := f.s.store.MarkChannelTokenChecked(f.tenant(t), ch.ID, time.Now().Add(-checked)); err != nil {
				t.Fatal(err)
			}
		}
		asked := 0
		f.plat.onVerify, f.plat.verifyErr = func() { asked++ }, errProviderLeak
		for range 2 {
			if got := f.verify(t, ch.ID); got["is_valid"] != false || got["error"] != cannotSay || got["token_status"] != domain.TokenStatusActive {
				t.Fatalf("%s: %v", name, got)
			}
		}
		if err := f.s.store.MarkChannelTokenChecked(f.tenant(t), ch.ID, time.Now()); err != nil { // by the daily check
			t.Fatal(err)
		}
		if got := f.verify(t, ch.ID); got["is_valid"] != true || asked != 1 {
			t.Fatalf("%s: %v after %d questions", name, got, asked)
		}
	}
}

// What the platform has said of the connection before does not count for the new one: it is asked again, and at once.
func TestCheckAfterConnectingAgain(t *testing.T) {
	worker := func(f *expiringFixture, id string) { // found by somebody else than the person who checks
		if err := f.s.store.UpdateChannelTokenStatus(f.tenant(t), id, domain.TokenStatusExpired, time.Now().Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	for name, tc := range map[string]struct {
		problem func(*expiringPlatform)
		meet    func(*expiringFixture, string)
	}{
		"another account":  {problem: func(p *expiringPlatform) { p.account = "s2" }},
		"refresh rejected": {problem: func(p *expiringPlatform) { p.refuseAll, p.refreshErr = true, domain.ErrRefreshRejected }},
		"by the worker":    {meet: worker},
	} {
		for _, silent := range []bool{false, true} {
			f := newExpiringFixture(t)
			ch := f.channel(t, "good", false)
			asked := 0
			f.plat.onVerify = func() { asked++ }
			if tc.problem != nil {
				tc.problem(f.plat)
			}
			if got := f.verify(t, ch.ID); got["is_valid"] != (tc.problem == nil) || asked != 1 {
				t.Fatalf("%s: %v after %d questions", name, got, asked)
			}
			if tc.meet != nil {
				tc.meet(f, ch.ID)
			}
			f.plat.account, f.plat.refuseAll, f.plat.refreshErr = "", false, nil
			f.plat.accounts, f.plat.grant = []string{"s1"}, domain.ConnectGrant{AccessToken: "good", RefreshToken: "hush", ExpiresAt: time.Now().Add(time.Hour)}
			wantRedirect(t, f.finish(t, "testplat", "code=c", f.begin(t)), "/?oauth=success&count=1")
			if silent {
				f.plat.verifyErr = errProviderLeak
			}
			for i := range 2 {
				got := f.verify(t, ch.ID)
				if asked != 2 || got["is_valid"] != !silent || silent && got["error"] != cannotSay || !silent && (got["debug_info"] != nil) != (i == 0) {
					t.Fatalf("%s, connected again, silent %t, check %d: %v after %d questions", name, silent, i+1, got, asked)
				}
			}
		}
	}
}

func TestCheckWithoutRedis(t *testing.T) {
	f := newExpiringFixture(t)
	ch := f.channel(t, "good", false)
	f.plat.onVerify = func() { t.Error("asked, although nobody can say when it was asked last") }
	f.s.redis = redis.NewClient("127.0.0.1:1", "", 0)
	if got := f.verify(t, ch.ID); got["is_valid"] != false || got["error"] != cannotSay {
		t.Fatalf("%v", got)
	}
}

// Facebook gives every Page calls of its own: it is asked every time, as before.
func TestFacebookIsAskedEveryTime(t *testing.T) {
	f := newExpiringFixture(t)
	asked := 0
	f.s.fbClient = facebook.NewClient("https://graph.facebook.com", "v20.0").WithHTTPClient(&http.Client{Transport: countedGraph{&asked}})
	f.s.registry = testRegistry(t, f.s.fbClient)
	page := facebookChannel(t, f.s, "")
	for range 2 {
		if got := f.verify(t, page.ID); got["is_valid"] != true || got["debug_info"] == nil {
			t.Fatalf("%v", got)
		}
	}
	if asked != 2 {
		t.Fatalf("asked %d times", asked)
	}
}

type countedGraph struct{ asked *int }

func (g countedGraph) RoundTrip(r *http.Request) (*http.Response, error) {
	*g.asked++
	return debugTokenGraph{`{"data":{"is_valid":true}}`}.RoundTrip(r)
}

// A connection ends with its refresh token. The access token, which ends within hours, is renewed without anybody.
func TestCheckTellsWhenTheConnectionEnds(t *testing.T) {
	soon, later := time.Now().Add(100*24*time.Hour), time.Now().Add(365*24*time.Hour)
	for name, tc := range map[string]struct {
		due     bool
		ends    *time.Time
		renewed time.Time
		want    int64
	}{
		"stored":                 {ends: &soon, want: soon.Unix()},
		"renewed with the token": {due: true, ends: &soon, renewed: later, want: later.Unix()},
		"never":                  {},
	} {
		f := newExpiringFixture(t)
		ch := f.channel(t, "good", tc.due)
		ch.RefreshTokenExpiresAt = tc.ends
		if _, err := f.s.store.UpsertChannel(f.tenant(t), ch); err != nil {
			t.Fatal(err)
		}
		f.plat.newEnd = tc.renewed
		info, _ := f.verify(t, ch.ID)["debug_info"].(map[string]any)
		if got, _ := info["expires_at"].(float64); info == nil || int64(got) != tc.want {
			t.Errorf("%s: %v, want %d", name, info, tc.want)
		}
	}
}

// Every check costs calls that all workspaces share.
func TestVerifyTokenAsksThePlatformSeldom(t *testing.T) {
	if verifyEvery != 10*time.Minute {
		t.Errorf("asked every %s", verifyEvery)
	}
	f := newExpiringFixture(t)
	ch := f.channel(t, "good", false)
	asked := 0
	f.plat.onVerify = func() { asked++ }
	verify := func() map[string]any {
		t.Helper()
		return f.verify(t, ch.ID)
	}
	if got := verify(); got["is_valid"] != true || got["debug_info"] == nil {
		t.Fatalf("first: %v", got)
	}
	for range 3 {
		if got := verify(); got["is_valid"] != true || got["token_status"] != domain.TokenStatusActive || got["last_checked_at"] == nil || got["debug_info"] != nil {
			t.Fatalf("again: %v", got)
		}
	}
	if asked != 1 {
		t.Fatalf("the platform was asked %d times", asked)
	}
	another := *ch
	another.ID, another.ExternalID = "", "s2"
	other, err := f.s.store.UpsertChannel(f.tenant(t), &another)
	if err != nil {
		t.Fatal(err)
	}
	if other.EncryptedRefreshToken, err = f.s.creds.SealRefreshToken(domain.DefaultOrganizationID, other.Platform, "s2", "hush"); err != nil {
		t.Fatal(err)
	}
	if other, err = f.s.store.UpsertChannel(f.tenant(t), other); err != nil {
		t.Fatal(err)
	}
	if got := f.verify(t, other.ID); got["is_valid"] != true || asked != 2 {
		t.Fatalf("each channel has a turn of its own: %v after %d questions", got, asked)
	}
	asked = 1
	if err := f.s.store.UpdateChannelTokenStatus(f.tenant(t), ch.ID, domain.TokenStatusExpired, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := verify(); got["is_valid"] != false || got["error"] != "token invalid" || asked != 1 {
		t.Fatalf("disconnected meanwhile: %v", got)
	}
}
