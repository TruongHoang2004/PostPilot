package worker

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/app/credentials"
	"github.com/TruongHoang2004/PostPilot/internal/database"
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

// The channel cannot be disconnected in time, or somebody connects it again at this moment: nothing is sent with the token
// all the same, and a later attempt looks once more.
func TestNothingIsSentToAnotherAccount(t *testing.T) {
	planned := func(t *testing.T, f *clipsFixture, id string, err error) {
		t.Helper()
		if !errors.Is(err, credentials.ErrOtherAccount) {
			t.Fatalf("got %v", err)
		}
		f.wantRetry(t, id, 1, 0, credentials.ErrOtherAccount.Error())
		f.wantStatus(t, domain.TokenStatusActive)
		f.wantTexts(t)
	}
	t.Run("the disconnection cannot be stored", func(t *testing.T) {
		f, p := newMovingFixture(t, "good")
		p.account = "clips-2"
		f.creds = credentials.New(lockedCredentials{f.store}, f.cipher, f.registry, func(domain.PlatformType) (domain.OAuthApp, bool) { return domain.OAuthApp{}, true }, f.logger).WithClock(func() time.Time { return f.clock })
		post := f.post(t)
		planned(t, f, post.ID, f.processor().ProcessPostByID(f.ctx, post.ID))
		f.wantTokens(t, p.published)
	})
	t.Run("connected again meanwhile", func(t *testing.T) {
		f, p := newMovingFixture(t, "good")
		p.account = "clips-2"
		p.onVerify = func() {
			p.onVerify = nil
			access, _ := f.cipher.Encrypt("new")
			refresh, _ := f.creds.SealRefreshToken(domain.DefaultOrganizationID, f.channel.Platform, f.channel.ExternalID, "another refresh token")
			expires := f.clock.Add(time.Hour)
			if _, err := f.store.UpsertChannel(f.ctx, &domain.Channel{Platform: f.channel.Platform, ExternalID: f.channel.ExternalID, Name: f.channel.Name, EncryptedAccessToken: access,
				TokenExpiresAt: &expires, EncryptedRefreshToken: refresh, TokenStatus: domain.TokenStatusActive, IsActive: true}); err != nil {
				t.Fatal(err)
			}
		}
		post := f.post(t)
		planned(t, f, post.ID, f.processor().ProcessPostByID(f.ctx, post.ID))
		f.wantTokens(t, p.published)

		p.account = f.channel.ExternalID
		if err := f.processor().ProcessPostByID(f.ctx, post.ID); err != nil {
			t.Fatal(err)
		}
		f.wantTokens(t, p.published, "new")
	})
}

// lockedCredentials is a store in which another process holds the credential of every channel.
type lockedCredentials struct{ database.Store }

func (lockedCredentials) RefreshChannelCredential(context.Context, string, time.Duration, database.CredentialFunc) (domain.ChannelCredential, error) {
	return domain.ChannelCredential{}, errors.New("canceling statement due to lock timeout")
}

// oneADay is a movingClips that takes one post of a workspace a day.
type oneADay struct{ *movingClips }

func (p oneADay) Describe() domain.PlatformDescriptor {
	d := p.movingClips.Describe()
	d.HasLimits = true
	return d
}

func (oneADay) WorkspaceShare(now time.Time) (int, string, time.Time) {
	return 1, "today", now.Add(3 * time.Hour)
}

// Posts that cannot go out today do not use up what all workspaces together may ask.
func TestPostsBeyondTheShareAskNothing(t *testing.T) {
	f, p := newMovingFixture(t, "good")
	f.useRegistry(t, oneADay{p})
	processor := f.processor()
	for range 5 {
		_ = processor.ProcessPostByID(f.ctx, f.post(t).ID)
	}
	f.wantTokens(t, p.verified, "good")
	f.wantTokens(t, p.published, "good")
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

// A person deletes a channel although a post is on its way. That is no fault, whatever the platform answers then.
func TestChannelIsDeletedDuringARun(t *testing.T) {
	for name, answer := range map[string]func(req domain.PublishRequest, remove func()) (*domain.PublishResult, error){
		"refused": func(_ domain.PublishRequest, remove func()) (*domain.PublishResult, error) {
			remove()
			return called("", errLeaky), errLeaky
		},
		"nothing can be stored": func(req domain.PublishRequest, remove func()) (*domain.PublishResult, error) {
			remove()
			if req.SaveHandle(domain.PublishHandle{"id": "clip-1"}) == nil {
				t.Error("the handle of a deleted post was stored")
			}
			return &domain.PublishResult{Pending: true}, nil
		},
		"working on it": func(req domain.PublishRequest, remove func()) (*domain.PublishResult, error) {
			err := req.SaveHandle(domain.PublishHandle{"id": "clip-1"})
			remove()
			return &domain.PublishResult{Pending: true}, err
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, p := newMovingFixture(t, "good")
			f.useRegistry(t, &stoppedClips{p, func(req domain.PublishRequest) (*domain.PublishResult, error) {
				return answer(req, func() {
					if _, open, err := f.store.RemoveChannel(f.ctx, f.channel.ID, true, time.Second); err != nil || open != 1 {
						t.Errorf("%d posts on their way, %v", open, err)
					}
				})
			}})
			if err := f.processor().ProcessPostByID(f.ctx, f.post(t).ID); err == nil {
				t.Fatal("the caller is told nothing")
			}
			if log := f.logs.String(); !strings.Contains(log, "deleted") || strings.Contains(log, "recovery will end it") || strings.Contains(log, "Could not store that the platform") {
				t.Fatalf("%s", log)
			}
			f.wantTexts(t)
		})
	}
}

// stoppedClips is a movingClips with an answer of its own.
type stoppedClips struct {
	*movingClips
	answer func(domain.PublishRequest) (*domain.PublishResult, error)
}

func (p *stoppedClips) Publish(_ context.Context, req domain.PublishRequest) (*domain.PublishResult, error) {
	return p.answer(req)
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
