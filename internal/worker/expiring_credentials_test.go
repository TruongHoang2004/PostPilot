package worker

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/app/credentials"
	"github.com/TruongHoang2004/PostPilot/internal/database"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/infra/redis"
)

// These tests follow a channel whose access token expires through every worker path.

const (
	textDisconnected  = "channel credential was rejected; reconnect the account"
	textUnavailable   = "channel credential could not be refreshed"
	textNotConfigured = "platform is not configured"
)

var errLeaky = errors.New("Post https://clips.example/token?refresh_token=hush: timeout")

type clipsError struct{ invalid bool }

func (e clipsError) Error() string        { return "clips refused the request" }
func (e clipsError) ErrorCode() int       { return 401 }
func (e clipsError) Subcode() int         { return 0 }
func (e clipsError) IsRetryable() bool    { return false }
func (e clipsError) IsTokenInvalid() bool { return e.invalid }
func (e clipsError) IsRateLimited() bool  { return false }

// clipsPlatform is a platform with expiring tokens. The access token "stale" is refused, everything else works.
type clipsPlatform struct {
	refreshes  int
	refreshErr error
	published  []string // access tokens
	firstStep  bool     // a step succeeds before the token is refused
	refuseAll  bool
	verified   []string
	verifyErr  error
	refusalErr bool   // VerifyToken reports a refused token as an error
	onVerify   func() // something that happens while the platform checks a token
	onRefresh  func()
	commented  []string
	read       []string
}

func (*clipsPlatform) Platform() domain.PlatformType { return "CLIPS" }
func (*clipsPlatform) Describe() domain.PlatformDescriptor {
	return domain.PlatformDescriptor{Platform: "CLIPS", DisplayName: "Clips", AccountNoun: "Studio", MediaTypes: []string{domain.MediaTypeNone}, Comments: true}
}
func (p *clipsPlatform) refuses(token string) bool { return p.refuseAll || token == "stale" }
func (p *clipsPlatform) Publish(_ context.Context, req domain.PublishRequest) (*domain.PublishResult, error) {
	p.published = append(p.published, req.AccessToken)
	res := &domain.PublishResult{}
	if p.firstStep {
		res.Steps = append(res.Steps, domain.PublishStepOutcome{Action: "UPLOAD"})
	}
	if p.refuses(req.AccessToken) {
		err := clipsError{invalid: true}
		res.Steps = append(res.Steps, domain.PublishStepOutcome{Action: "PUBLISH", Error: err})
		return res, err
	}
	res.ExternalPostID = "clip-1"
	return res, nil
}
func (p *clipsPlatform) VerifyToken(_ context.Context, token string) (*domain.TokenHealthResult, error) {
	p.verified = append(p.verified, token)
	if p.onVerify != nil {
		p.onVerify()
	}
	if p.refusalErr && p.refuses(token) {
		return nil, clipsError{invalid: true}
	}
	return &domain.TokenHealthResult{IsValid: !p.refuses(token)}, p.verifyErr
}
func (p *clipsPlatform) Comment(_ context.Context, req domain.CommentRequest) (*domain.CommentResult, error) {
	p.commented = append(p.commented, req.AccessToken)
	return &domain.CommentResult{CommentID: "c-1"}, nil
}
func (p *clipsPlatform) PageSnapshot(_ context.Context, req domain.PageStatsRequest) (*domain.PageSnapshot, error) {
	p.read = append(p.read, req.AccessToken)
	return &domain.PageSnapshot{Followers: 5}, nil
}
func (p *clipsPlatform) PostEngagement(context.Context, domain.PostStatsRequest) (*domain.PostEngagement, error) {
	return &domain.PostEngagement{}, nil
}
func (p *clipsPlatform) Refresh(context.Context, domain.OAuthApp, string) (*domain.TokenGrant, error) {
	p.refreshes++
	if p.onRefresh != nil {
		p.onRefresh()
	}
	if p.refreshErr != nil {
		return nil, p.refreshErr
	}
	return &domain.TokenGrant{AccessToken: "fresh", ExpiresAt: time.Now().Add(2 * time.Hour), RefreshToken: "next"}, nil
}

type clipsFixture struct {
	*messageFixture
	plat  *clipsPlatform
	creds *credentials.Service
	clock time.Time
	app   bool
	logs  *strings.Builder
}

// newClipsFixture connects one CLIPS account whose access token is due, or valid for an hour.
func newClipsFixture(t *testing.T, access string, due bool) *clipsFixture {
	t.Helper()
	f := &clipsFixture{messageFixture: newMessageFixture(t, noGraph(t)), plat: &clipsPlatform{}, clock: time.Now(), app: true, logs: &strings.Builder{}}
	f.useRegistry(t, f.plat)
	expires := f.clock.Add(time.Hour)
	if due {
		expires = f.clock.Add(time.Minute)
	}
	enc, _ := f.cipher.Encrypt(access)
	refresh, err := f.creds.SealRefreshToken(domain.DefaultOrganizationID, "CLIPS", "clips-1", "hush")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.DeleteChannel(f.ctx, f.channel.ID); err != nil {
		t.Fatal(err)
	}
	ch, err := f.store.UpsertChannel(f.ctx, &domain.Channel{Platform: "CLIPS", ExternalID: "clips-1", Name: "Kênh A", EncryptedAccessToken: enc, TokenExpiresAt: &expires,
		EncryptedRefreshToken: refresh, TokenStatus: domain.TokenStatusActive, IsActive: true})
	if err != nil {
		t.Fatal(err)
	}
	f.channel = ch
	return f
}

func (f *clipsFixture) useRegistry(t *testing.T, adapters ...domain.PublisherPort) {
	t.Helper()
	registry, err := domain.NewPublisherRegistry(adapters...)
	if err != nil {
		t.Fatal(err)
	}
	f.logger = slog.New(slog.NewTextHandler(f.logs, nil))
	f.registry = registry
	f.creds = credentials.New(f.store, f.cipher, registry, func(domain.PlatformType) (domain.OAuthApp, bool) {
		return domain.OAuthApp{ClientID: "id", ClientSecret: "hush"}, f.app
	}, f.logger).WithClock(func() time.Time { return f.clock })
}

func (f *clipsFixture) processor() *Processor {
	return NewProcessor(f.cfg, f.store, redis.NewInMemoryClient(), f.creds, f.registry, f.notif, f.logger)
}

func (f *clipsFixture) scheduler() *Scheduler {
	return NewScheduler(f.cfg, f.store, redis.NewInMemoryClient(), f.creds, f.registry, f.notif, f.logger)
}

func (f *clipsFixture) status(t *testing.T) string {
	t.Helper()
	ch, err := f.store.GetChannelByID(f.ctx, f.channel.ID)
	if err != nil {
		t.Fatal(err)
	}
	return ch.TokenStatus
}

func (f *clipsFixture) wantStatus(t *testing.T, want string) {
	t.Helper()
	if got := f.status(t); got != want {
		t.Fatalf("channel status %s, want %s", got, want)
	}
}

func (f *clipsFixture) wantTokens(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("platform was called with %q, want %q", got, want)
	}
}

// wantRetry checks that a post waits for its next attempt after the usual backoff.
func (f *clipsFixture) wantRetry(t *testing.T, id string, attempt, code int, message string) {
	t.Helper()
	post, err := f.store.GetPostByID(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if post.Status != domain.PostStatusFailed || post.NextRetryAt == nil || post.RetryCount != attempt || post.LastErrorCode != code || post.LastErrorMessage != message {
		t.Fatalf("post = %s retry %v count %d code %d %q", post.Status, post.NextRetryAt, post.RetryCount, post.LastErrorCode, post.LastErrorMessage)
	}
	if wait := time.Until(*post.NextRetryAt) - domain.RetryDelay(attempt); wait > time.Second || wait < -5*time.Second {
		t.Fatalf("next retry at %s does not follow the backoff", post.NextRetryAt)
	}
}

func (f *clipsFixture) wantRetryCount(t *testing.T, id string, want int) {
	t.Helper()
	if post, err := f.store.GetPostByID(f.ctx, id); err != nil || post.RetryCount != want {
		t.Fatalf("retry count %d (%v), want %d", post.RetryCount, err, want)
	}
}

// noSecrets checks everything an operator or the database can see.
func (f *clipsFixture) noSecrets(t *testing.T, postID string) {
	t.Helper()
	seen := f.logs.String() + strings.Join(f.texts, "\n")
	if postID != "" {
		post, _ := f.store.GetPostByID(f.ctx, postID)
		seen += post.LastErrorMessage
	}
	if strings.Contains(seen, "hush") || strings.Contains(seen, "https://clips.example") {
		t.Fatalf("a secret leaked: %s", seen)
	}
}

func TestPublishRefreshesADueToken(t *testing.T) {
	f := newClipsFixture(t, "old", true)
	post := f.post(t, "first")
	if err := f.processor().ProcessPostByID(f.ctx, post.ID); err != nil {
		t.Fatal(err)
	}
	f.wantTokens(t, f.plat.published, "fresh")
	f.wantTokens(t, f.plat.commented, "fresh")
	f.wantStatus(t, domain.TokenStatusActive)
}

// credentialFailures are the reasons a due token cannot be replaced.
var credentialFailures = []struct {
	name    string
	arrange func(t *testing.T, f *clipsFixture)
	err     error
	text    string
	status  string
}{
	{"rejected", func(_ *testing.T, f *clipsFixture) {
		f.plat.refreshErr = errors.Join(domain.ErrRefreshRejected, errLeaky)
	}, credentials.ErrChannelDisconnected, textDisconnected, domain.TokenStatusExpired},
	{"unavailable", func(_ *testing.T, f *clipsFixture) { f.plat.refreshErr = errLeaky }, credentials.ErrCredentialUnavailable, textUnavailable, domain.TokenStatusActive},
	{"no application", func(_ *testing.T, f *clipsFixture) { f.app = false }, credentials.ErrPlatformNotConfigured, textNotConfigured, domain.TokenStatusActive},
}

func TestPublishWithoutAUsableCredential(t *testing.T) {
	for _, tc := range credentialFailures {
		t.Run(tc.name, func(t *testing.T) {
			f := newClipsFixture(t, "old", true)
			tc.arrange(t, f)
			post := f.post(t)
			run := func() {
				t.Helper()
				if err := f.processor().ProcessPostByID(f.ctx, post.ID); err == nil || err.Error() != tc.text {
					t.Fatalf("error %v, want %q", err, tc.text)
				}
				f.clock = f.clock.Add(time.Minute) // the next attempt is at least the first backoff away
			}
			run()
			switch tc.name {
			case "rejected":
				f.wantFailedPost(t, post.ID, 190, textDisconnected)
				f.wantRetryCount(t, post.ID, 0)
				f.wantTexts(t, "❌ Đăng lỗi · Kênh A\nKhâu: Kiểm tra kết nối Studio\nLý do: Studio mất kết nối, cần kết nối lại Clips")
			case "unavailable":
				f.wantRetry(t, post.ID, 1, 0, textUnavailable)
				f.wantTexts(t)
				run()
				f.wantRetry(t, post.ID, 2, 0, textUnavailable)
				run()
				f.wantFailedPost(t, post.ID, 0, textUnavailable)
				f.wantRetryCount(t, post.ID, 3)
				f.wantTexts(t, "❌ Đăng lỗi · Kênh A\nKhâu: Kiểm tra kết nối Studio\nLý do: chưa làm mới được kết nối Clips\nĐã thử 3 lần")
				if f.plat.refreshes != 3 {
					t.Fatalf("%d refreshes for 3 attempts", f.plat.refreshes)
				}
			default:
				f.wantFailedPost(t, post.ID, 0, textNotConfigured)
				f.wantRetryCount(t, post.ID, 0)
				f.wantTexts(t, "❌ Đăng lỗi · Kênh A\nKhâu: Kiểm tra kết nối Studio\nLý do: PostPilot chưa cấu hình Clips")
			}
			f.wantStatus(t, tc.status)
			f.wantTokens(t, f.plat.published)
			if logs, _ := f.store.ListPublishLogsByPost(f.ctx, post.ID); len(logs) != 0 {
				t.Fatalf("a refresh must not be recorded as a publish step: %+v", logs)
			}
			f.noSecrets(t, post.ID)
		})
	}
}

func TestPublishWithARefusedToken(t *testing.T) {
	t.Run("renewed and retried", func(t *testing.T) {
		f := newClipsFixture(t, "stale", false)
		post := f.post(t)
		if err := f.processor().ProcessPostByID(f.ctx, post.ID); err == nil {
			t.Fatal("want the platform's error")
		}
		f.wantRetry(t, post.ID, 1, 401, "clips refused the request")
		f.wantStatus(t, domain.TokenStatusActive)
		f.wantTexts(t)
		if err := f.processor().ProcessPostByID(f.ctx, post.ID); err != nil {
			t.Fatal(err)
		}
		f.wantTokens(t, f.plat.published, "stale", "fresh")
	})
	t.Run("after a step that succeeded", func(t *testing.T) {
		f := newClipsFixture(t, "stale", false)
		f.plat.firstStep = true
		post := f.post(t)
		_ = f.processor().ProcessPostByID(f.ctx, post.ID)
		f.wantFailedPost(t, post.ID, 401, "clips refused the request")
		f.wantTokens(t, f.plat.published, "stale")
		f.wantStatus(t, domain.TokenStatusActive)
		f.wantTexts(t, "❌ Đăng lỗi · Kênh A\nKhâu: PUBLISH\nLý do: Clips từ chối quyền truy cập của Studio")
	})
	t.Run("and the refresh is unavailable", func(t *testing.T) {
		f := newClipsFixture(t, "stale", false)
		f.plat.refreshErr = errLeaky
		post := f.post(t)
		_ = f.processor().ProcessPostByID(f.ctx, post.ID)
		f.wantRetry(t, post.ID, 1, 401, "clips refused the request")
		f.wantStatus(t, domain.TokenStatusActive)
		f.wantTexts(t)
		f.noSecrets(t, post.ID)
	})
	t.Run("and the refresh is rejected on the second attempt", func(t *testing.T) {
		f := newClipsFixture(t, "stale", false)
		f.plat.refreshErr = errLeaky
		post := f.post(t)
		_ = f.processor().ProcessPostByID(f.ctx, post.ID)
		f.clock, f.plat.refreshErr = f.clock.Add(time.Minute), domain.ErrRefreshRejected
		_ = f.processor().ProcessPostByID(f.ctx, post.ID)
		f.wantFailedPost(t, post.ID, 190, textDisconnected)
		f.wantRetryCount(t, post.ID, 2)
		f.wantTexts(t, "❌ Đăng lỗi · Kênh A\nKhâu: Kiểm tra kết nối Studio\nLý do: Studio mất kết nối, cần kết nối lại Clips\nĐã thử 2 lần")
	})
	t.Run("and the refresh is rejected", func(t *testing.T) {
		f := newClipsFixture(t, "stale", false)
		f.plat.refreshErr = domain.ErrRefreshRejected
		post := f.post(t)
		if err := f.processor().ProcessPostByID(f.ctx, post.ID); err == nil || err.Error() != textDisconnected {
			t.Fatalf("got %v", err)
		}
		f.wantFailedPost(t, post.ID, 190, textDisconnected)
		f.wantStatus(t, domain.TokenStatusExpired)
		f.wantTexts(t, "❌ Đăng lỗi · Kênh A\nKhâu: Kiểm tra kết nối Studio\nLý do: Studio mất kết nối, cần kết nối lại Clips")
	})
	t.Run("on the last attempt", func(t *testing.T) {
		f := newClipsFixture(t, "stale", false)
		f.plat.refuseAll = true
		post := f.post(t)
		for range 3 {
			_ = f.processor().ProcessPostByID(f.ctx, post.ID)
			f.clock = f.clock.Add(time.Minute)
		}
		f.wantFailedPost(t, post.ID, 401, "clips refused the request")
		f.wantStatus(t, domain.TokenStatusActive)
		f.wantTexts(t, "❌ Đăng lỗi · Kênh A\nKhâu: PUBLISH\nLý do: Clips từ chối quyền truy cập của Studio\nĐã thử 3 lần")
	})
}

// contextStore refuses to write for a caller that has gone, as database/sql does; the in-memory store does not care.
type contextStore struct{ database.Store }

func (s contextStore) StartPost(ctx context.Context, id, queued, run string) (*domain.Post, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.Store.StartPost(ctx, id, queued, run)
}
func (s contextStore) RenewRun(ctx context.Context, id, run string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Store.RenewRun(ctx, id, run)
}
func (s contextStore) MarkPostPublished(ctx context.Context, id string, pub domain.Publication) (domain.PublishRecord, error) {
	if err := ctx.Err(); err != nil {
		return domain.PublishRecord{}, err
	}
	return s.Store.MarkPostPublished(ctx, id, pub)
}
func (s contextStore) MarkPostFailedOrRetry(ctx context.Context, id, run string, end domain.RunFailure) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Store.MarkPostFailedOrRetry(ctx, id, run, end)
}
func (s contextStore) SavePublishHandle(ctx context.Context, id, run, sealed string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Store.SavePublishHandle(ctx, id, run, sealed)
}
func (s contextStore) MarkPostAwaiting(ctx context.Context, id, run string, first time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Store.MarkPostAwaiting(ctx, id, run, first)
}
func (s contextStore) ClaimPoll(ctx context.Context, lease time.Duration) (*domain.AwaitingPost, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.Store.ClaimPoll(ctx, lease)
}
func (s contextStore) PlanPoll(ctx context.Context, id, run string, after time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Store.PlanPoll(ctx, id, run, after)
}

// A worker that stops during a refresh must leave the post waiting for its next attempt, not PROCESSING for ever.
func TestPublishInterruptedDuringARefresh(t *testing.T) {
	for name, tc := range map[string]struct {
		access  string
		due     bool
		code    int
		message string
	}{
		"before publishing": {"old", true, 0, textUnavailable},
		"after a refusal":   {"stale", false, 401, "clips refused the request"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newClipsFixture(t, tc.access, tc.due)
			post := f.post(t)
			proc := NewProcessor(f.cfg, contextStore{f.store}, redis.NewInMemoryClient(), f.creds, f.registry, f.notif, f.logger)
			f.plat.onRefresh = proc.cutAll
			if err := proc.ProcessPostByID(f.ctx, post.ID); err == nil {
				t.Fatal("want an error")
			}
			f.wantRetry(t, post.ID, 1, tc.code, tc.message)
			f.plat.onRefresh = nil
			if err := f.processor().ProcessPostByID(f.ctx, post.ID); err != nil {
				t.Fatal(err)
			}
			if last := f.plat.published[len(f.plat.published)-1]; last != "fresh" {
				t.Fatalf("the refreshed token was not used: %q", f.plat.published)
			}
		})
	}
	t.Run("on the last attempt", func(t *testing.T) {
		f := newClipsFixture(t, "old", true)
		post := f.post(t)
		if err := failedPost(f.ctx, f.store, post.ID, 2, 0, "before"); err != nil {
			t.Fatal(err)
		}
		proc := NewProcessor(f.cfg, contextStore{f.store}, redis.NewInMemoryClient(), f.creds, f.registry, f.notif, f.logger)
		f.plat.onRefresh = proc.cutAll
		_ = proc.ProcessPostByID(f.ctx, post.ID)
		f.wantFailedPost(t, post.ID, 0, textUnavailable)
		f.wantTexts(t, "❌ Đăng lỗi · Kênh A\nKhâu: Kiểm tra kết nối Studio\nLý do: chưa làm mới được kết nối Clips\nĐã thử 3 lần")
	})
}

func TestTokenCheckOfAnExpiringChannel(t *testing.T) {
	alert := []string{"❌ Studio mất kết nối · Kênh A\nCần kết nối lại Clips"}
	for _, tc := range []struct {
		name     string
		access   string
		due      bool
		arrange  func(f *clipsFixture)
		status   string
		checked  bool
		verified []string
		texts    []string
	}{
		{"valid", "good", false, nil, domain.TokenStatusActive, true, []string{"good"}, nil},
		{"due", "old", true, nil, domain.TokenStatusActive, true, []string{"fresh"}, nil},
		{"refused, renewed", "stale", false, nil, domain.TokenStatusActive, true, []string{"stale", "fresh"}, nil},
		{"refused as an error, renewed", "stale", false, func(f *clipsFixture) { f.plat.refusalErr = true }, domain.TokenStatusActive, true, []string{"stale", "fresh"}, nil},
		{"disconnected elsewhere meanwhile", "good", false, func(f *clipsFixture) {
			f.plat.onVerify = func() {
				_ = f.store.UpdateChannelTokenStatus(f.ctx, f.channel.ID, domain.TokenStatusExpired, f.clock)
			}
		}, domain.TokenStatusExpired, true, []string{"good"}, nil},
		{"refused, renewed, refused again", "stale", false, func(f *clipsFixture) { f.plat.refuseAll = true }, domain.TokenStatusActive, false, []string{"stale", "fresh"}, nil},
		{"refused, refresh rejected", "stale", false, func(f *clipsFixture) { f.plat.refreshErr = domain.ErrRefreshRejected }, domain.TokenStatusExpired, false, []string{"stale"}, alert},
		{"refused, refresh unavailable", "stale", false, func(f *clipsFixture) { f.plat.refreshErr = errLeaky }, domain.TokenStatusActive, false, []string{"stale"}, nil},
		{"no answer", "good", false, func(f *clipsFixture) { f.plat.verifyErr = errLeaky }, domain.TokenStatusActive, false, []string{"good"}, nil},
		{"due, rejected", "old", true, func(f *clipsFixture) { f.plat.refreshErr = domain.ErrRefreshRejected }, domain.TokenStatusExpired, false, nil, alert},
		{"due, unavailable", "old", true, func(f *clipsFixture) { f.plat.refreshErr = errLeaky }, domain.TokenStatusActive, false, nil, nil},
		{"due, no application", "old", true, func(f *clipsFixture) { f.app = false }, domain.TokenStatusActive, false, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newClipsFixture(t, tc.access, tc.due)
			if tc.arrange != nil {
				tc.arrange(f)
			}
			f.scheduler().checkOrganizationTokens(f.ctx)
			f.wantChannel(t, tc.status, tc.checked)
			f.wantTokens(t, f.plat.verified, tc.verified...)
			f.wantTexts(t, tc.texts...)
			f.noSecrets(t, "")
		})
	}
	for name, tc := range map[string]struct {
		arrange func(f *clipsFixture)
		log     string
	}{
		"unavailable":    {func(f *clipsFixture) { f.plat.refreshErr = errLeaky }, `level=WARN msg="Channel token not checked this round"`},
		"no application": {func(f *clipsFixture) { f.app = false }, `level=ERROR msg="Channel token cannot be checked"`},
	} {
		t.Run("log line when "+name, func(t *testing.T) {
			f := newClipsFixture(t, "old", true)
			tc.arrange(f)
			f.scheduler().checkOrganizationTokens(f.ctx)
			if !strings.Contains(f.logs.String(), tc.log) {
				t.Fatalf("no %s in %s", tc.log, f.logs)
			}
		})
	}
	t.Run("a disconnected channel is reported at each check", func(t *testing.T) {
		f := newClipsFixture(t, "old", true)
		f.plat.refreshErr = domain.ErrRefreshRejected
		f.scheduler().checkOrganizationTokens(f.ctx)
		f.scheduler().checkOrganizationTokens(f.ctx)
		f.wantTexts(t, alert[0], alert[0])
		if f.plat.refreshes != 1 {
			t.Fatalf("%d refreshes", f.plat.refreshes)
		}
	})
}

func TestCommentRetryOnAnExpiringChannel(t *testing.T) {
	setup := func(t *testing.T) (*clipsFixture, string) {
		f := newClipsFixture(t, "old", true)
		post := f.post(t, "first")
		if err := publishedAs(f.ctx, f.store, post.ID, "clip-1"); err != nil {
			t.Fatal(err)
		}
		comments, _ := f.store.ListPostComments(f.ctx, post.ID)
		if err := f.store.SetPostCommentResult(f.ctx, comments[0].ID, domain.CommentFailed, "", "before"); err != nil {
			t.Fatal(err)
		}
		return f, post.ID
	}
	t.Run("due", func(t *testing.T) {
		f, id := setup(t)
		if tried, err := f.processor().RetryFailedComments(f.ctx, id); tried != 1 || err != nil {
			t.Fatalf("tried %d, %v", tried, err)
		}
		f.wantTokens(t, f.plat.commented, "fresh")
	})
	for _, tc := range credentialFailures {
		t.Run(tc.name, func(t *testing.T) {
			f, id := setup(t)
			tc.arrange(t, f)
			if tried, err := f.processor().RetryFailedComments(f.ctx, id); tried != 0 || err == nil || err.Error() != tc.text {
				t.Fatalf("tried %d, %v", tried, err)
			}
			if comments, _ := f.store.ListPostComments(f.ctx, id); comments[0].Status != domain.CommentFailed {
				t.Fatalf("comment is %s", comments[0].Status)
			}
			f.wantStatus(t, tc.status)
			f.noSecrets(t, id)
		})
	}
}

func TestPageHealthOfAnExpiringChannel(t *testing.T) {
	collect := func(f *clipsFixture) error {
		_, err := NewHealthCollector(f.store, f.creds, f.registry, f.notif, "", f.logger).CollectChannel(f.ctx, *f.channel)
		return err
	}
	t.Run("due", func(t *testing.T) {
		f := newClipsFixture(t, "old", true)
		if err := collect(f); err != nil {
			t.Fatal(err)
		}
		f.wantTokens(t, f.plat.read, "fresh")
	})
	for _, tc := range credentialFailures {
		t.Run(tc.name, func(t *testing.T) {
			f := newClipsFixture(t, "old", true)
			tc.arrange(t, f)
			want := tc.err
			if tc.name == "rejected" {
				want = ErrHealthChannelUnusable
			}
			if err := collect(f); !errors.Is(err, want) {
				t.Fatalf("got %v, want %v", err, want)
			}
			f.wantStatus(t, tc.status)
			f.noSecrets(t, "")
		})
	}
}

// A platform that lost its adapter, or whose adapter cannot refresh, is a configuration problem, not a disconnect.
func TestRefreshWithoutAnAdapterThatCan(t *testing.T) {
	for name, adapters := range map[string][]domain.PublisherPort{"no adapter": nil, "adapter without refresh": {plainClips{}}} {
		t.Run(name, func(t *testing.T) {
			f := newClipsFixture(t, "old", true)
			f.useRegistry(t, adapters...)
			ch, _ := f.store.GetChannelByID(f.ctx, f.channel.ID)
			if _, err := f.creds.AccessToken(f.ctx, ch); !errors.Is(err, credentials.ErrPlatformNotConfigured) || err.Error() != textNotConfigured {
				t.Fatalf("got %v", err)
			}
			f.wantStatus(t, domain.TokenStatusActive)
		})
	}
	t.Run("empty client id", func(t *testing.T) {
		f := newClipsFixture(t, "old", true)
		creds := credentials.New(f.store, f.cipher, f.registry, func(domain.PlatformType) (domain.OAuthApp, bool) { return domain.OAuthApp{}, true }, f.logger)
		ch, _ := f.store.GetChannelByID(f.ctx, f.channel.ID)
		if _, err := creds.AccessToken(f.ctx, ch); !errors.Is(err, credentials.ErrPlatformNotConfigured) || f.plat.refreshes != 0 {
			t.Fatalf("got %v after %d refreshes", err, f.plat.refreshes)
		}
	})
}

// plainClips is CLIPS without the refresh capability.
type plainClips struct{}

func (plainClips) Platform() domain.PlatformType { return "CLIPS" }
func (plainClips) Describe() domain.PlatformDescriptor {
	return domain.PlatformDescriptor{Platform: "CLIPS", DisplayName: "Clips", AccountNoun: "Studio", MediaTypes: []string{domain.MediaTypeNone}}
}
func (plainClips) Publish(context.Context, domain.PublishRequest) (*domain.PublishResult, error) {
	return nil, errors.New("not used")
}
func (plainClips) VerifyToken(context.Context, string) (*domain.TokenHealthResult, error) {
	return nil, errors.New("not used")
}

// A corrupt token is not an attempt at publishing, however often the post was tried before.
func TestFacebookUndecryptableTokenAlertHasNoAttemptCount(t *testing.T) {
	f := newMessageFixture(t, func(http.ResponseWriter, *http.Request) {})
	f.breakToken(t)
	post := f.post(t)
	if err := failedPost(f.ctx, f.store, post.ID, 1, 1, "before"); err != nil {
		t.Fatal(err)
	}
	_ = f.processor().ProcessPostByID(f.ctx, post.ID)
	if after, _ := f.store.GetPostByID(f.ctx, post.ID); after.RetryCount != 1 {
		t.Fatalf("retry count %d", after.RetryCount)
	}
	f.wantTexts(t, "❌ Đăng lỗi · Shop A\nKhâu: Kiểm tra kết nối Page\nLý do: Page mất kết nối, cần kết nối lại Facebook")
}
