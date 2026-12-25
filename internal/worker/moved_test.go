package worker

import (
	"context"
	"errors"
	"testing"

	"github.com/TruongHoang2004/PostPilot/internal/app/credentials"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// movingClips is CLIPS, where a token can come to act on another account.
type movingClips struct {
	*clipsPlatform
	account, name string // what the token acts on
	remark        string
}

func (p *movingClips) Describe() domain.PlatformDescriptor {
	d := p.clipsPlatform.Describe()
	d.AccountMoves = true
	return d
}

func (p *movingClips) VerifyToken(ctx context.Context, token string) (*domain.TokenHealthResult, error) {
	health, err := p.clipsPlatform.VerifyToken(ctx, token)
	if health != nil {
		health.AccountID, health.AccountName = p.account, p.name
	}
	return health, err
}

func (p *movingClips) Publish(ctx context.Context, req domain.PublishRequest) (*domain.PublishResult, error) {
	res, err := p.clipsPlatform.Publish(ctx, req)
	res.Remark = p.remark
	return res, err
}

func newMovingFixture(t *testing.T, access string) (*clipsFixture, *movingClips) {
	t.Helper()
	f := newClipsFixture(t, access, false)
	p := &movingClips{clipsPlatform: f.plat, account: f.channel.ExternalID, name: f.channel.Name}
	f.useRegistry(t, p)
	return f, p
}

// A post never goes to an account that nobody has connected, and nothing but that stops it.
func TestPublishOnTheConnectedAccountOnly(t *testing.T) {
	const moved = "❌ Đăng lỗi · Kênh A\nKhâu: Kiểm tra kết nối Studio\nLý do: tài khoản đang dùng một Studio khác, cần kết nối lại Clips"
	for name, tc := range map[string]struct {
		access  string
		arrange func(*movingClips)
		sent    []string // access tokens
	}{
		"the connected one":        {"good", func(*movingClips) {}, []string{"good"}},
		"nobody can say":           {"good", func(p *movingClips) { p.verifyErr = errLeaky }, []string{"good"}},
		"the platform names none":  {"good", func(p *movingClips) { p.account = "" }, []string{"good"}},
		"refused, renewed":         {"stale", func(*movingClips) {}, []string{"fresh"}},
		"another one":              {"good", func(p *movingClips) { p.account = "clips-2" }, nil},
		"renewed, and another one": {"stale", func(p *movingClips) { p.account = "clips-2" }, nil},
	} {
		t.Run(name, func(t *testing.T) {
			f, p := newMovingFixture(t, tc.access)
			tc.arrange(p)
			post := f.post(t)
			err := f.processor().ProcessPostByID(f.ctx, post.ID)
			f.wantTokens(t, p.published, tc.sent...)
			if tc.sent != nil {
				if err != nil {
					t.Fatal(err)
				}
				f.wantStatus(t, domain.TokenStatusActive)
				return
			}
			if !errors.Is(err, credentials.ErrAccountChanged) {
				t.Fatalf("got %v", err)
			}
			f.wantFailedPost(t, post.ID, 190, "the token belongs to another account now: "+textDisconnected)
			f.wantRetryCount(t, post.ID, 0)
			f.wantStatus(t, domain.TokenStatusExpired)
			f.wantTexts(t, moved)
		})
	}
}

// What the platform has taken goes on where it began.
func TestOpenPublicationIsNotCheckedForItsAccount(t *testing.T) {
	f, p := newMovingFixture(t, "good")
	p.account = "clips-2"
	limited := &limitFixture{messageFixture: f.messageFixture}
	post := limited.ended(t, f.channel, domain.RunFailure{RetryCount: 1}, domain.PublishHandle{"id": "1"}, nil)
	if err := f.processor().uploadPostByID(f.ctx, post.ID); err != nil {
		t.Fatal(err)
	}
	f.wantTokens(t, p.published, "good")
	f.wantTokens(t, p.verified)
}

// The regular check finds out too: people hear why they have to connect again, and see the name the account has now.
func TestTokenCheckLooksAtTheAccount(t *testing.T) {
	f, p := newMovingFixture(t, "good")
	p.name = "Kênh A, mới"
	f.scheduler().checkOrganizationTokens(f.ctx)
	if ch, _ := f.store.GetChannelByID(f.ctx, f.channel.ID); ch.Name != "Kênh A, mới" || ch.TokenStatus != domain.TokenStatusActive || ch.LastCheckedAt == nil {
		t.Fatalf("%+v", ch)
	}
	p.name = ""
	f.scheduler().checkOrganizationTokens(f.ctx)
	if ch, _ := f.store.GetChannelByID(f.ctx, f.channel.ID); ch.Name != "Kênh A, mới" {
		t.Fatalf("the name was lost: %+v", ch)
	}
	f.wantTexts(t)

	p.account = "clips-2"
	f.scheduler().checkOrganizationTokens(f.ctx)
	f.wantStatus(t, domain.TokenStatusExpired)
	f.wantTexts(t, "❌ Studio mất kết nối · Kênh A, mới\nLý do: tài khoản đang dùng một Studio khác\nCần kết nối lại Clips")
}

func TestRemarkOnAPublishedPost(t *testing.T) {
	f, p := newMovingFixture(t, "good")
	p.remark = "Clips đang để video ở chế độ Riêng tư"
	post := f.post(t, "first")
	if err := f.processor().ProcessPostByID(f.ctx, post.ID); err != nil {
		t.Fatal(err)
	}
	f.wantTexts(t, "✅ Đã đăng · Kênh A\nClips đang để video ở chế độ Riêng tư\nBình luận: 1/1")
}

// A platform without statistics says so, whatever the state of the channel.
func TestStatisticsOfAPlatformThatHasNone(t *testing.T) {
	f := newClipsFixture(t, "good", false)
	f.useRegistry(t, plainClips{})
	for _, status := range []string{domain.TokenStatusActive, domain.TokenStatusExpired} {
		if err := f.store.UpdateChannelTokenStatus(f.ctx, f.channel.ID, status, f.clock); err != nil {
			t.Fatal(err)
		}
		ch, _ := f.store.GetChannelByID(f.ctx, f.channel.ID)
		if _, err := f.scheduler().HealthCollector().CollectChannel(f.ctx, *ch); !errors.Is(err, ErrHealthUnsupported) {
			t.Fatalf("%s: %v", status, err)
		}
	}
}
