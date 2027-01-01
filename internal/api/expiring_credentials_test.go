package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/app/credentials"
	"github.com/TruongHoang2004/PostPilot/internal/crypto"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/platform/facebook"
	"github.com/TruongHoang2004/PostPilot/internal/worker"
)

var errProviderLeak = errors.New("Post https://testplat.example/token?refresh_token=hush: timeout")

// expiringPlatform is TESTPLAT with access tokens that expire: it can be connected, refreshed, commented on and read.
type expiringPlatform struct {
	connectablePlatform
	grant      domain.ConnectGrant // what Exchange returns; every account gets it
	withhold   string              // account that gets no refresh token
	accounts   []string
	refreshErr error
	newEnd     time.Time // when the refresh token of a renewal ends
	refuseAll  bool
	verifyErr  error
	account    string // the one a token acts on, if the platform says so
	refusalErr bool
	onVerify   func()
	revoked    []domain.TokenGrant
	revokeErr  error
	onRevoke   func()
}

type refusal struct{ error }

func (refusal) ErrorCode() int       { return 401 }
func (refusal) Subcode() int         { return 0 }
func (refusal) IsRetryable() bool    { return false }
func (refusal) IsTokenInvalid() bool { return true }
func (refusal) IsRateLimited() bool  { return false }

func (p *expiringPlatform) Describe() domain.PlatformDescriptor {
	d := p.connectablePlatform.Describe()
	d.Comments, d.MediaTypes = true, append(d.MediaTypes, domain.MediaTypeNone)
	return d
}
func (p *expiringPlatform) Exchange(context.Context, domain.OAuthApp, string, string) (*domain.ConnectGrant, error) {
	return &p.grant, nil
}
func (p *expiringPlatform) ListAccounts(_ context.Context, _ domain.OAuthApp, grant domain.ConnectGrant) (*domain.ConnectListing, error) {
	listing := &domain.ConnectListing{AccountID: "tp-user", AccountName: "TP User"}
	for _, id := range p.accounts {
		acc := domain.ConnectableAccount{ExternalID: id, Name: "Studio " + id, AccessToken: grant.AccessToken, RefreshToken: grant.RefreshToken, ExpiresAt: grant.ExpiresAt, RefreshExpiresAt: grant.RefreshExpiresAt}
		if id == p.withhold {
			acc.RefreshToken = ""
		}
		listing.Accounts = append(listing.Accounts, acc)
	}
	return listing, nil
}
func (p *expiringPlatform) Refresh(context.Context, domain.OAuthApp, string) (*domain.TokenGrant, error) {
	if p.refreshErr != nil {
		return nil, p.refreshErr
	}
	return &domain.TokenGrant{AccessToken: "fresh", ExpiresAt: time.Now().Add(2 * time.Hour), RefreshToken: "next", RefreshExpiresAt: p.newEnd}, nil
}
func (p *expiringPlatform) VerifyToken(_ context.Context, token string) (*domain.TokenHealthResult, error) {
	valid := token != "stale" && !p.refuseAll
	if p.onVerify != nil {
		p.onVerify()
	}
	if p.refusalErr && !valid {
		return nil, refusal{errors.New("refused")}
	}
	return &domain.TokenHealthResult{IsValid: valid, AccountID: p.account, Info: domain.TokenInfo{IsValid: valid, Type: "STUDIO", Scopes: []string{"video.publish"}}}, p.verifyErr
}
func (p *expiringPlatform) Comment(context.Context, domain.CommentRequest) (*domain.CommentResult, error) {
	return &domain.CommentResult{CommentID: "c"}, nil
}
func (p *expiringPlatform) PageSnapshot(context.Context, domain.PageStatsRequest) (*domain.PageSnapshot, error) {
	return &domain.PageSnapshot{}, nil
}
func (p *expiringPlatform) PostEngagement(context.Context, domain.PostStatsRequest) (*domain.PostEngagement, error) {
	return &domain.PostEngagement{}, nil
}

type expiringFixture struct {
	*platformFixture
	plat *expiringPlatform
	app  bool
}

func newExpiringFixture(t *testing.T) *expiringFixture {
	t.Helper()
	f := &expiringFixture{platformFixture: newPlatformFixture(t), plat: &expiringPlatform{}, app: true}
	registry, err := domain.NewPublisherRegistry(facebook.NewPublisherAdapter(f.s.fbClient), f.plat)
	if err != nil {
		t.Fatal(err)
	}
	f.s.registry = registry
	f.s.logger = slog.New(slog.NewTextHandler(f.logs, nil))
	f.s.creds = credentials.New(f.s.store, f.s.cipher, registry, func(domain.PlatformType) (domain.OAuthApp, bool) {
		return domain.OAuthApp{ClientID: "id", ClientSecret: "hush"}, f.app
	}, f.s.logger)
	f.s.processor = worker.NewProcessor(f.s.cfg, f.s.store, f.s.redis, f.s.creds, registry, f.s.notifier, f.s.logger)
	return f
}

func (f *expiringFixture) tenant(t *testing.T) context.Context {
	return domain.WithTenantContext(t.Context(), domain.DefaultTenantContext())
}

// channel stores a TESTPLAT account whose access token is due, or valid for an hour.
func (f *expiringFixture) channel(t *testing.T, access string, due bool) *domain.Channel {
	t.Helper()
	enc, _ := f.s.cipher.Encrypt(access)
	refresh, err := f.s.creds.SealRefreshToken(domain.DefaultOrganizationID, "TESTPLAT", "s1", "hush")
	if err != nil {
		t.Fatal(err)
	}
	expires := time.Now().Add(time.Hour)
	if due {
		expires = time.Now().Add(time.Minute)
	}
	ch, err := f.s.store.UpsertChannel(f.tenant(t), &domain.Channel{Platform: "TESTPLAT", ExternalID: "s1", Name: "Studio One", EncryptedAccessToken: enc, TokenExpiresAt: &expires,
		EncryptedRefreshToken: refresh, TokenStatus: domain.TokenStatusActive, IsActive: true})
	if err != nil {
		t.Fatal(err)
	}
	return ch
}

func (f *expiringFixture) noSecrets(t *testing.T, body string) {
	t.Helper()
	if seen := body + f.logs.String(); strings.Contains(seen, "hush") || strings.Contains(seen, "https://testplat.example/token") {
		t.Fatalf("a secret leaked: %s", seen)
	}
}

func TestVerifyTokenOfAnExpiringChannel(t *testing.T) {
	const (
		valid        = `{"channel_id":"CHANNEL","debug_info":{"is_valid":true,"app_id":"","type":"STUDIO","expires_at":0,"scopes":["video.publish"]},"is_valid":true,"token_status":"ACTIVE"}`
		disconnected = `{"channel_id":"CHANNEL","error":"token invalid","is_valid":false,"token_status":"EXPIRED"}`
		unavailable  = `{"channel_id":"CHANNEL","error":"token verification unavailable; check connection and retry","is_valid":false,"token_status":"ACTIVE"}`
		moved        = `{"account_changed":true,"channel_id":"CHANNEL","error":"token invalid","is_valid":false,"token_status":"EXPIRED"}`
	)
	for _, tc := range []struct {
		name, access string
		due          bool
		arrange      func(f *expiringFixture)
		code         int
		body, status string
		checked      bool
	}{
		{"valid", "good", false, nil, 200, valid, domain.TokenStatusActive, true},
		{"due", "old", true, nil, 200, valid, domain.TokenStatusActive, true},
		{"refused, renewed", "stale", false, nil, 200, valid, domain.TokenStatusActive, true},
		{"refused as an error, renewed", "stale", false, func(f *expiringFixture) { f.plat.refusalErr = true }, 200, valid, domain.TokenStatusActive, true},
		{"disconnected elsewhere meanwhile", "good", false, func(f *expiringFixture) {
			f.plat.onVerify = func() {
				_ = f.s.store.UpdateChannelTokenStatus(f.tenant(t), f.channels(t)[0].ID, domain.TokenStatusExpired, time.Now())
			}
		}, 200, valid, domain.TokenStatusExpired, true},
		{"refused, renewed, refused again", "stale", false, func(f *expiringFixture) { f.plat.refuseAll = true }, 200, unavailable, domain.TokenStatusActive, false},
		{"refused, refresh rejected", "stale", false, func(f *expiringFixture) { f.plat.refreshErr = domain.ErrRefreshRejected }, 200, disconnected, domain.TokenStatusExpired, false},
		{"refused, refresh unavailable", "stale", false, func(f *expiringFixture) { f.plat.refreshErr = errProviderLeak }, 200, unavailable, domain.TokenStatusActive, false},
		{"no answer", "good", false, func(f *expiringFixture) { f.plat.verifyErr = errProviderLeak }, 200, unavailable, domain.TokenStatusActive, false},
		{"the same account", "good", false, func(f *expiringFixture) { f.plat.account = "s1" }, 200, valid, domain.TokenStatusActive, true},
		{"another account", "good", false, func(f *expiringFixture) { f.plat.account = "s2" }, 200, moved, domain.TokenStatusExpired, false},
		{"due, rejected", "old", true, func(f *expiringFixture) { f.plat.refreshErr = domain.ErrRefreshRejected }, 200, disconnected, domain.TokenStatusExpired, false},
		{"due, unavailable", "old", true, func(f *expiringFixture) { f.plat.refreshErr = errProviderLeak }, 200, unavailable, domain.TokenStatusActive, false},
		{"due, no application", "old", true, func(f *expiringFixture) { f.app = false }, 500, `{"error":"platform is not configured"}`, domain.TokenStatusActive, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newExpiringFixture(t)
			ch := f.channel(t, tc.access, tc.due)
			if tc.arrange != nil {
				tc.arrange(f)
			}
			code, body := callAsOwner(t, f.s, f.h, "POST", "/api/v1/channels/"+ch.ID+"/verify-token")
			if want := strings.ReplaceAll(tc.body, "CHANNEL", ch.ID); code != tc.code || body != want {
				t.Fatalf("got %d %s\nwant %d %s", code, body, tc.code, want)
			}
			after, err := f.s.store.GetChannelByID(f.tenant(t), ch.ID)
			if err != nil || after.TokenStatus != tc.status || (after.LastCheckedAt != nil) != tc.checked {
				t.Fatalf("stored %+v, %v", after, err)
			}
			f.noSecrets(t, body)
		})
	}
}

func TestExpiringChannelFailuresOverHTTP(t *testing.T) {
	const (
		rejected    = "channel credential was rejected; reconnect the account"
		unavailable = "channel credential could not be refreshed"
		missing     = "platform is not configured"
		statistics  = "Không đọc được số liệu từ Facebook: "
	)
	for _, tc := range []struct {
		name       string
		arrange    func(f *expiringFixture)
		text       string
		healthCode int
		health     string
	}{
		{"rejected", func(f *expiringFixture) { f.plat.refreshErr = errors.Join(domain.ErrRefreshRejected, errProviderLeak) }, rejected, 409, "Page đang tắt hoặc token không còn hợp lệ; hãy kết nối lại Facebook."},
		{"unavailable", func(f *expiringFixture) { f.plat.refreshErr = errProviderLeak }, unavailable, 502, statistics + unavailable},
		{"no application", func(f *expiringFixture) { f.app = false }, missing, 502, statistics + missing},
	} {
		for endpoint, want := range map[string]struct {
			code int
			text string
		}{"publish": {502, tc.text}, "comments": {502, tc.text}, "health": {tc.healthCode, tc.health}} {
			t.Run(tc.name+" "+endpoint, func(t *testing.T) {
				f := newExpiringFixture(t)
				ch := f.channel(t, "old", true)
				tc.arrange(f)
				post, err := f.s.store.CreatePost(f.tenant(t), &domain.Post{ChannelID: ch.ID, Content: "x", MediaType: domain.MediaTypeNone, Status: domain.PostStatusScheduled, ScheduledAt: time.Now().UTC(), MaxRetries: 3, Comments: []domain.PostComment{{Content: "first"}}})
				if err != nil {
					t.Fatal(err)
				}
				path := "/api/v1/posts/" + post.ID + "/publish-now?sync=true"
				switch endpoint {
				case "comments":
					_, _ = f.s.store.MarkPostPublished(f.tenant(t), post.ID, domain.Publication{ExternalPostID: "clip", PublishedAt: time.Now().UTC()})
					comments, _ := f.s.store.ListPostComments(f.tenant(t), post.ID)
					_ = f.s.store.SetPostCommentResult(f.tenant(t), comments[0].ID, domain.CommentFailed, "", "before")
					path = "/api/v1/posts/" + post.ID + "/comments/retry"
				case "health":
					path = "/api/v1/channels/" + ch.ID + "/health/refresh"
				}
				code, body := callAsOwner(t, f.s, f.h, "POST", path)
				var out struct {
					Error string `json:"error"`
				}
				_ = json.Unmarshal([]byte(body), &out)
				if code != want.code || out.Error != want.text {
					t.Fatalf("got %d %s\nwant %d %s", code, body, want.code, want.text)
				}
				f.noSecrets(t, body)
			})
		}
	}
}

func TestConnectStoresExpiringCredentials(t *testing.T) {
	f := newExpiringFixture(t)
	expires, dies := time.Now().Add(2*time.Hour).UTC().Truncate(time.Microsecond), time.Now().Add(4320*time.Hour).UTC().Truncate(time.Microsecond)
	binding := crypto.Binding("refresh_token", domain.DefaultOrganizationID, "TESTPLAT", "s1")
	stored := func(access, refresh string, expires, dies time.Time) {
		t.Helper()
		list := f.channels(t)
		if len(list) != 1 || list[0].TokenStatus != domain.TokenStatusActive || list[0].TokenExpiresAt == nil || !list[0].TokenExpiresAt.Equal(expires) {
			t.Fatalf("got %+v", list)
		}
		gotAccess, _ := f.s.cipher.Decrypt(list[0].EncryptedAccessToken)
		gotRefresh, err := f.s.cipher.DecryptBound(list[0].EncryptedRefreshToken, binding)
		if gotAccess != access || gotRefresh != refresh {
			t.Fatalf("stored access %q refresh %q %v", gotAccess, gotRefresh, err)
		}
		if got := list[0].RefreshTokenExpiresAt; dies.IsZero() != (got == nil) || got != nil && !got.Equal(dies) {
			t.Fatalf("refresh token expiry %v, want %v", got, dies)
		}
	}
	f.plat.accounts = []string{"s1"}
	f.plat.grant = domain.ConnectGrant{AccessToken: "a1", RefreshToken: "r1", ExpiresAt: expires, RefreshExpiresAt: dies}
	wantRedirect(t, f.finish(t, "testplat", "code=c1", f.begin(t)), "/?oauth=success&count=1")
	stored("a1", "r1", expires, dies)

	if err := f.s.store.UpdateChannelTokenStatus(f.tenant(t), f.channels(t)[0].ID, domain.TokenStatusExpired, time.Now()); err != nil {
		t.Fatal(err)
	}
	f.plat.grant = domain.ConnectGrant{AccessToken: "a2", RefreshToken: "r2", ExpiresAt: expires.Add(time.Hour)}
	wantRedirect(t, f.finish(t, "testplat", "code=c2", f.begin(t)), "/?oauth=success&count=1")
	stored("a2", "r2", expires.Add(time.Hour), time.Time{})
}

func TestConnectRefusesAnAccountThatWouldStopWorking(t *testing.T) {
	f := newExpiringFixture(t)
	f.plat.accounts, f.plat.withhold = []string{"s1", "s2"}, "s2"
	f.plat.grant = domain.ConnectGrant{AccessToken: "a1", RefreshToken: "r1"}
	wantRedirect(t, f.finish(t, "testplat", "code=c1", f.begin(t)), connectFailure("TestPlat did not grant lasting access; connect again and approve every permission"))
	if len(f.channels(t)) != 0 || len(f.connections(t)) != 0 {
		t.Fatal("nothing may be stored")
	}
}

// What belongs to another workspace leaves nothing here, not even its name: nobody could delete it again.
func TestAnAccountOfAnotherWorkspaceLeavesNothing(t *testing.T) {
	f := newExpiringFixture(t)
	other := domain.WithTenantContext(t.Context(), &domain.TenantContext{OrganizationID: "11111111-2222-3333-4444-555555555555"})
	if _, err := f.s.store.UpsertChannel(other, &domain.Channel{Platform: "TESTPLAT", ExternalID: "s1", Name: "x", EncryptedAccessToken: "x", IsActive: true}); err != nil {
		t.Fatal(err)
	}
	f.plat.grant = domain.ConnectGrant{AccessToken: "a1", RefreshToken: "r1", ExpiresAt: time.Now().Add(time.Hour)}
	f.plat.accounts = []string{"s1"}
	wantRedirect(t, f.finish(t, "testplat", "code=c1", f.begin(t)),
		connectFailure("Các tài khoản TestPlat sau đã được liên kết với một workspace khác nên không thể kết nối lại: Studio s1"))
	if left := f.connections(t); len(left) != 0 {
		t.Fatalf("left behind: %+v", left)
	}
	f.plat.accounts = []string{"s1", "s2"}
	wantRedirect(t, f.finish(t, "testplat", "code=c2", f.begin(t)), "/?oauth=success&count=1&skipped=Studio+s1")
	if made := f.connections(t); len(made) != 1 || made[0].AccountID != "tp-user" || made[0].PageCount != 1 {
		t.Fatalf("got %+v", made)
	}
}

// A channel without its connection would have nobody to ask when its access ends.
func TestNoChannelWithoutItsConnection(t *testing.T) {
	f := newExpiringFixture(t)
	f.s.store = connectFailStore{f.s.store, "connection"}
	f.plat.grant = domain.ConnectGrant{AccessToken: "a1", RefreshToken: "r1", ExpiresAt: time.Now().Add(time.Hour)}
	f.plat.accounts = []string{"s1", "s2"}
	wantRedirect(t, f.finish(t, "testplat", "code=c1", f.begin(t)),
		connectFailure("cannot record the TestPlat connection; retry after storage is available"))
	if got := f.channels(t); len(got) != 0 {
		t.Fatalf("stored: %+v", got)
	}
}

func TestFacebookChannelsHaveNoRefreshCredential(t *testing.T) {
	f := newConnectFixture(t, &connectGraph{})
	if rec := f.exchange(t, "OWNER", `{"short_lived_user_token":"x"}`); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	list := f.channels(t)
	if len(list) == 0 {
		t.Fatal("no channel connected")
	}
	for _, ch := range list {
		if ch.HasRefreshToken() || ch.TokenExpiresAt != nil || ch.RefreshTokenExpiresAt != nil {
			t.Fatalf("got %+v", ch)
		}
	}
}
