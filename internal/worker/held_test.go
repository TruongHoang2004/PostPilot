package worker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/app/credentials"
	"github.com/TruongHoang2004/PostPilot/internal/database"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/infra/redis"
)

// limitError is a refusal with a limit, or without one when wait is 0. text is what the adapter tells operators.
type limitError struct {
	stubPlatformError
	limit domain.Limit
	text  string
}

func (limitError) Error() string                          { return "no more today" }
func (limitError) IsRetryable() bool                      { return true }
func (e limitError) OperatorText() string                 { return e.text }
func (e limitError) PublisherLimit() (domain.Limit, bool) { return e.limit, e.limit.Wait != 0 }

func limitedFor(s domain.LimitScope, wait time.Duration) error {
	return limitError{limit: domain.Limit{Scope: s, Wait: wait}}
}

// busyPlatform is a platform with limits. It counts the publications that were started and those that were continued.
type busyPlatform struct {
	name             domain.PlatformType
	ownMedia         bool
	answer           func(domain.PublishRequest) (*domain.PublishResult, error)
	started, resumed []string // channel external ids
}

func (p *busyPlatform) Platform() domain.PlatformType { return p.name }
func (p *busyPlatform) Describe() domain.PlatformDescriptor {
	return domain.PlatformDescriptor{Platform: p.name, DisplayName: "Busy" + string(p.name), AccountNoun: "Kênh", MediaTypes: []string{domain.MediaTypeNone}, OwnMediaOnly: p.ownMedia, HasLimits: true}
}
func (p *busyPlatform) Publish(_ context.Context, req domain.PublishRequest) (*domain.PublishResult, error) {
	calls := &p.started
	if len(req.Handle) > 0 {
		calls = &p.resumed
	}
	*calls = append(*calls, req.Channel.ExternalID)
	return p.answer(req)
}
func (*busyPlatform) VerifyToken(context.Context, string) (*domain.TokenHealthResult, error) {
	return &domain.TokenHealthResult{IsValid: true}, nil
}

// called is the result of one call to the platform, which every adapter reports as a step.
func called(id string, err error) *domain.PublishResult {
	return &domain.PublishResult{ExternalPostID: id, Steps: []domain.PublishStepOutcome{{Action: "START", Error: err}}}
}

func (p *busyPlatform) refuse(err error) {
	p.answer = func(domain.PublishRequest) (*domain.PublishResult, error) { return called("", err), err }
}

func (p *busyPlatform) accept() {
	p.answer = func(domain.PublishRequest) (*domain.PublishResult, error) { return called("v1", nil), nil }
}

// sharingPlatform is a busyPlatform with a quota for all workspaces.
type sharingPlatform struct {
	*busyPlatform
	share  int
	period string
	ends   time.Time
}

func (p *sharingPlatform) WorkspaceShare(time.Time) (int, string, time.Time) {
	return p.share, p.period, p.ends
}

// limitFixture has two channels of A and one of B, and one Redis for all its processors.
type limitFixture struct {
	*messageFixture
	a, b       *busyPlatform
	a1, a2, b1 *domain.Channel
	redis      *redis.Client
}

func newLimitFixture(t *testing.T) *limitFixture {
	f := &limitFixture{messageFixture: newMessageFixture(t, noGraph(t)), a: &busyPlatform{name: "A"}, b: &busyPlatform{name: "B"}, redis: redis.NewInMemoryClient()}
	f.a.accept()
	f.b.accept()
	f.use(t, f.a, f.b)
	enc, _ := f.cipher.Encrypt("token")
	connect := func(platform domain.PlatformType, id string) *domain.Channel {
		ch, err := f.store.UpsertChannel(f.ctx, &domain.Channel{Platform: platform, ExternalID: id, Name: id, EncryptedAccessToken: enc, TokenStatus: domain.TokenStatusActive, IsActive: true})
		if err != nil {
			t.Fatal(err)
		}
		return ch
	}
	f.a1, f.a2, f.b1 = connect("A", "a1"), connect("A", "a2"), connect("B", "b1")
	return f
}

func (f *limitFixture) use(t *testing.T, adapters ...domain.PublisherPort) {
	t.Helper()
	registry, err := domain.NewPublisherRegistry(adapters...)
	if err != nil {
		t.Fatal(err)
	}
	f.registry = registry
}

func (f *limitFixture) limitedProcessor() *Processor {
	return NewProcessor(f.cfg, f.store, f.redis, testCreds(f.store, f.cipher, f.registry), f.registry, f.notif, f.logger)
}

func (f *limitFixture) hold(t *testing.T, name string, until time.Time, reason string) {
	t.Helper()
	if err := f.redis.Hold(f.ctx, name, redis.Hold{Until: until, Reason: reason}); err != nil {
		t.Fatal(err)
	}
}

// over lets the time of a hold pass.
func (f *limitFixture) over(t *testing.T, name string) {
	t.Helper()
	last, err := f.redis.LastHold(f.ctx, name)
	last.Until = time.Now()
	if err := errors.Join(err, f.redis.Hold(f.ctx, name, last), f.redis.Leave(f.ctx, f.a1.OrganizationID, name), f.redis.Leave(f.ctx, theirID, name)); err != nil {
		t.Fatal(err)
	}
}

const theirID = "11111111-1111-4111-8111-111111111111"

// elsewhere runs do in another workspace, which has a channel of A.
func (f *limitFixture) elsewhere(t *testing.T, do func(theirs *domain.Channel)) {
	t.Helper()
	defer func(ctx context.Context) { f.ctx = ctx }(f.ctx)
	f.ctx = domain.WithTenantContext(context.Background(), &domain.TenantContext{OrganizationID: theirID})
	enc, _ := f.cipher.Encrypt("token")
	theirs, err := f.store.UpsertChannel(f.ctx, &domain.Channel{OrganizationID: theirID, Platform: "A", ExternalID: "x1", Name: "x1", EncryptedAccessToken: enc, TokenStatus: domain.TokenStatusActive, IsActive: true})
	if err != nil {
		t.Fatal(err)
	}
	do(theirs)
}

func (f *limitFixture) wantHeld(t *testing.T, wait time.Duration, names ...string) {
	t.Helper()
	hold, err := f.redis.Held(f.ctx, names...)
	if left := time.Until(hold.Until); err != nil || (wait == 0) != hold.Until.IsZero() || wait > 0 && (left > wait || left < wait-10*time.Second) {
		t.Fatalf("%v held until %s, %v, want %s", names, hold.Until, err, wait)
	}
}

// publish runs a new post of the channel once.
func (f *limitFixture) publish(t *testing.T, channel *domain.Channel, change func(*domain.Post)) *domain.Post {
	t.Helper()
	f.channel = channel
	return f.run(t, f.postIn(t, domain.PostStatusScheduled, 0, change))
}

// run runs a post once and returns it as it is then. f.texts holds what the operators read meanwhile.
func (f *limitFixture) run(t *testing.T, post *domain.Post) *domain.Post {
	t.Helper()
	f.texts = nil
	_ = f.limitedProcessor().ProcessPostByID(f.ctx, post.ID)
	post, err := f.store.GetPostByID(f.ctx, post.ID)
	if err != nil {
		t.Fatal(err)
	}
	return post
}

// ended is a new post of the channel whose last run ended like this.
func (f *limitFixture) ended(t *testing.T, channel *domain.Channel, end domain.RunFailure, handle domain.PublishHandle, change func(*domain.Post)) *domain.Post {
	t.Helper()
	f.channel = channel
	post := f.postIn(t, domain.PostStatusQueued, 0, change)
	if _, err := f.store.StartPost(f.ctx, post.ID, post.PublishRun, "earlier"); err != nil {
		t.Fatal(err)
	}
	if handle != nil {
		sealed, err := testCreds(f.store, f.cipher, f.registry).SealHandle(f.ctx, post, handle)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.store.SavePublishHandle(f.ctx, post.ID, "earlier", sealed); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.store.MarkPostFailedOrRetry(f.ctx, post.ID, "earlier", end); err != nil {
		t.Fatal(err)
	}
	return post
}

// wantWaiting checks that the post waits, and what operators read about it; reason "": nothing.
func (f *limitFixture) wantWaiting(t *testing.T, post *domain.Post, wait time.Duration, reason string) {
	t.Helper()
	if at := post.WaitingUntil(); at == nil || post.RetryCount != 0 || post.OutcomeUnknown {
		t.Fatalf("the post does not wait: %s, retries %d, code %d, next %v, %q", post.Status, post.RetryCount, post.LastErrorCode, post.NextRetryAt, post.LastErrorMessage)
	}
	if left := time.Until(*post.NextRetryAt); left > wait+time.Second || left < wait-10*time.Second {
		t.Fatalf("tried again in %s, want %s", left, wait)
	}
	var want []string
	if reason != "" {
		want = []string{waitingText(post.ChannelName, reason, *post.NextRetryAt)}
	}
	if !slices.Equal(f.texts, want) {
		t.Fatalf("operators read %q, want %q", f.texts, want)
	}
}

func waitingText(channel, reason string, until time.Time) string {
	return fmt.Sprintf("⏳ Tạm hoãn · %s\nLý do: %s\nThử lại lúc %s", channel, reason, until.UTC().Add(7*time.Hour).Format("15:04, 02/01"))
}

const limitOfA = "đã chạm giới hạn của BusyA"

func dueAgo(ago time.Duration) func(*domain.Post) {
	return func(p *domain.Post) { p.ScheduledAt = time.Now().UTC().Add(-ago) }
}

func TestRefusedByALimit(t *testing.T) {
	const h = time.Hour
	for _, tc := range []struct {
		name        string
		scope       domain.LimitScope
		asked, wait time.Duration
		told        bool
	}{
		{"account, short", domain.LimitChannel, 10 * time.Minute, 10 * time.Minute, false},
		{"account, long", domain.LimitChannel, 4 * h, 4 * h, true},
		{"application", domain.LimitPlatform, 5*h + 20*time.Minute, 5*h + 20*time.Minute, true},
		{"no wait at all", domain.LimitChannel, time.Nanosecond, time.Minute, false},
		{"a negative wait", domain.LimitPlatform, -h, time.Minute, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLimitFixture(t)
			reason := ""
			if tc.told {
				reason = "hết lượt hôm nay"
			}
			f.a.refuse(limitError{limit: domain.Limit{Scope: tc.scope, Wait: tc.asked}, text: "hết lượt hôm nay"})
			post := f.publish(t, f.a1, nil)
			f.wantWaiting(t, post, tc.wait, reason)
			if post.LastErrorMessage != "hết lượt hôm nay (no more today)" {
				t.Errorf("stored %q", post.LastErrorMessage)
			}

			f.a.accept()
			f.wantWaiting(t, f.publish(t, f.a1, nil), tc.wait, reason)
			other, started := f.publish(t, f.a2, nil), []string{"a1", "a2"}
			if tc.scope == domain.LimitPlatform {
				f.wantWaiting(t, other, tc.wait, reason)
				started = started[:1]
			} else if other.Status != domain.PostStatusPublished {
				t.Fatalf("another account waits: %s %s", other.Status, other.LastErrorMessage)
			}
			if got := f.publish(t, f.b1, nil); got.Status != domain.PostStatusPublished {
				t.Fatalf("another platform waits: %s %s", got.Status, got.LastErrorMessage)
			}
			if !slices.Equal(f.a.started, started) {
				t.Fatalf("asked %v, want %v", f.a.started, started)
			}
		})
	}
}

// A platform that does not tell how long its limit lasts is asked less and less often, however many posts wait and
// however late they are, until it publishes one.
func TestRefusedAgainAndAgain(t *testing.T) {
	for name, scope := range map[string]domain.LimitScope{"account": domain.LimitChannel, "application": domain.LimitPlatform} {
		t.Run(name, func(t *testing.T) {
			f := newLimitFixture(t)
			held := map[domain.LimitScope]string{domain.LimitChannel: channelHold(*f.a1), domain.LimitPlatform: platformHold(*f.a1)}[scope]
			f.channel = f.a1
			var posts []*domain.Post
			for i := range 5 {
				posts = append(posts, f.postIn(t, domain.PostStatusScheduled, 0, dueAgo(time.Duration(i)*time.Hour)))
			}
			// The hold has ended, and all posts are tried again: the first one asks, and all wait for the same time.
			allWait := func(minutes ...time.Duration) {
				t.Helper()
				for _, wait := range minutes {
					f.over(t, held)
					f.a.started = nil
					for _, post := range posts {
						if got := f.run(t, post); got.WaitingUntil() == nil || time.Until(*got.NextRetryAt).Round(time.Minute) != wait*time.Minute {
							t.Fatalf("tried again at %v, want in %d minutes", got.NextRetryAt, wait)
						}
					}
					if len(f.a.started) != 1 {
						t.Fatalf("asked %d times", len(f.a.started))
					}
				}
			}
			f.a.refuse(limitedFor(scope, time.Second))
			allWait(1, 2, 4, 8, 16, 32, 60, 60)
			f.a.refuse(limitedFor(scope, 3*time.Hour)) // now it tells
			allWait(180, 180)
			f.a.refuse(limitedFor(scope, time.Second))
			allWait(60)

			f.over(t, held)
			f.a.accept()
			if got := f.run(t, posts[0]); got.Status != domain.PostStatusPublished {
				t.Fatalf("%s %s", got.Status, got.LastErrorMessage)
			}
			posts = posts[1:]
			f.a.refuse(limitedFor(scope, time.Second))
			allWait(1, 2)
		})
	}
}

// Only a post the platform has taken now tells that it takes posts again. One it took earlier can come out any time.
func TestWhatEndsARefusal(t *testing.T) {
	out, pending := &domain.PublishResult{ExternalPostID: "v1"}, &domain.PublishResult{Pending: true}
	for name, tc := range map[string]struct {
		open   bool // a publication started before
		answer *domain.PublishResult
		ends   bool
	}{
		"started and published":       {false, out, true},
		"started, platform works":     {false, pending, true},
		"went on and published":       {true, out, false},
		"went on, platform works":     {true, pending, false},
		"started, nothing to know by": {false, &domain.PublishResult{}, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newLimitFixture(t)
			if err := f.redis.Hold(f.ctx, channelHold(*f.a1), redis.Hold{Until: time.Now().Add(-time.Minute), Wait: 16 * time.Minute}); err != nil {
				t.Fatal(err)
			}
			f.a.answer = func(req domain.PublishRequest) (*domain.PublishResult, error) {
				if len(req.Handle) == 0 && tc.answer.Pending {
					if err := req.SaveHandle(domain.PublishHandle{"session": "a session of the platform"}); err != nil {
						t.Error(err)
					}
				}
				return tc.answer, nil
			}
			f.channel = f.a1
			post := f.postIn(t, domain.PostStatusScheduled, 0, nil)
			if tc.open {
				post = f.ended(t, f.a1, domain.RunFailure{RetryCount: 1}, domain.PublishHandle{"session": "a session of the platform"}, nil)
			}
			f.run(t, post)
			if last, err := f.redis.LastHold(f.ctx, channelHold(*f.a1)); err != nil || last.Until.IsZero() != tc.ends {
				t.Fatalf("remembered %+v, %v", last, err)
			}
		})
	}
}

// After a wait one post of the workspace asks. The others wait for its answer, whatever the number of loops that try them.
func TestOneAsksForAll(t *testing.T) {
	for name, scope := range map[string]domain.LimitScope{"account": domain.LimitChannel, "application": domain.LimitPlatform} {
		t.Run(name, func(t *testing.T) {
			f := newLimitFixture(t)
			held := map[domain.LimitScope]string{domain.LimitChannel: channelHold(*f.a1), domain.LimitPlatform: platformHold(*f.a1)}[scope]
			refusal := limitError{limit: domain.Limit{Scope: scope, Wait: time.Second}, text: "hết lượt"}
			f.a.refuse(refusal)
			f.channel = f.a1
			first := f.publish(t, f.a1, nil)
			for _, answer := range []error{refusal, errors.New("cut"), nil} {
				f.over(t, held)
				f.a.started = nil
				f.a.answer = func(domain.PublishRequest) (*domain.PublishResult, error) {
					if len(f.a.started) > 1 {
						t.Fatal("two posts ask at once")
					}
					for range 2 {
						other := f.publish(t, f.a1, nil) // of another loop, while the platform has not answered yet
						if f.wantWaiting(t, other, time.Minute, ""); !strings.HasPrefix(other.LastErrorMessage, "hết lượt (Throttled: ") {
							t.Errorf("stored %q", other.LastErrorMessage)
						}
					}
					if answer != nil {
						return called("", answer), answer
					}
					return called("v1", nil), nil
				}
				post := f.publish(t, f.a1, nil)
				if (post.Status == domain.PostStatusPublished) != (answer == nil) {
					t.Fatalf("%s %s", post.Status, post.LastErrorMessage)
				}
			}
			f.a.accept()
			for _, post := range []*domain.Post{first, f.postIn(t, domain.PostStatusScheduled, 0, nil)} {
				if got := f.run(t, post); got.Status != domain.PostStatusPublished {
					t.Fatalf("the platform takes posts again: %s %s", got.Status, got.LastErrorMessage)
				}
			}
		})
	}
}

// A workspace whose posts are refused for what they are does not hold up the others. A limit holds everybody.
func TestEveryWorkspaceAsks(t *testing.T) {
	f := newLimitFixture(t)
	platform := platformHold(*f.a1)
	f.hold(t, platform, time.Now().Add(-time.Second), "hết lượt")
	f.a.refuse(errors.New("title too long"))
	f.publish(t, f.a1, nil)
	f.a.refuse(limitedFor(domain.LimitPlatform, time.Second))
	f.wantWaiting(t, f.publish(t, f.a2, nil), time.Minute, "")
	if n := len(f.a.started); n != 1 {
		t.Fatalf("%d posts of the workspace have asked", n)
	}
	f.elsewhere(t, func(theirs *domain.Channel) {
		if f.publish(t, theirs, nil); len(f.a.started) != 2 {
			t.Fatal("the other workspace has to wait")
		}
	})
	f.wantHeld(t, time.Minute, platform)
	f.over(t, platform)
	f.publish(t, f.a1, nil)
	f.elsewhere(t, func(theirs *domain.Channel) {
		if f.publish(t, theirs, nil); len(f.a.started) != 3 {
			t.Fatal("the platform was asked although it takes no post")
		}
	})
	f.over(t, platform)
	f.a.accept()
	f.elsewhere(t, func(theirs *domain.Channel) {
		if post := f.publish(t, theirs, nil); post.Status != domain.PostStatusPublished {
			t.Fatalf("%s %s", post.Status, post.LastErrorMessage)
		}
	})
	for range 2 {
		if post := f.publish(t, f.a1, nil); post.Status != domain.PostStatusPublished {
			t.Fatalf("the platform takes posts again: %s %s", post.Status, post.LastErrorMessage)
		}
	}
}

// One that may ask and sends nothing after all lets the next one do it. After a call without a clear answer the others
// wait as if it had not come back.
func TestOneThatDoesNotAskLeaves(t *testing.T) {
	cut := errors.New("cut")
	for name, tc := range map[string]struct {
		asked bool
		run   func(*testing.T, *limitFixture)
	}{
		"its file is gone": {false, func(t *testing.T, f *limitFixture) {
			f.a.ownMedia = true
			f.publish(t, f.a1, clip(clipURL))
			f.a.ownMedia = false
		}},
		"its channel has no token": {false, func(t *testing.T, f *limitFixture) {
			if _, err := f.store.UpsertChannel(f.ctx, &domain.Channel{Platform: "A", ExternalID: "a1", Name: "a1", EncryptedAccessToken: "broken", TokenStatus: domain.TokenStatusActive, IsActive: true}); err != nil {
				t.Fatal(err)
			}
			f.publish(t, f.a1, nil)
		}},
		"its share is used up": {false, func(t *testing.T, f *limitFixture) {
			quota := &sharingPlatform{busyPlatform: f.a, period: "p", ends: time.Now().Add(time.Hour)}
			f.use(t, quota)
			f.publish(t, f.a1, nil)
			quota.share = 1
		}},
		"the adapter finds a mistake": {false, func(t *testing.T, f *limitFixture) {
			f.a.answer = func(domain.PublishRequest) (*domain.PublishResult, error) { return &domain.PublishResult{}, cut }
			f.publish(t, f.a1, nil)
		}},
		"the adapter returns nothing": {false, func(t *testing.T, f *limitFixture) {
			f.a.answer = func(domain.PublishRequest) (*domain.PublishResult, error) { return nil, cut }
			f.publish(t, f.a1, nil)
		}},
		"the open publication cannot be given up": {false, func(t *testing.T, f *limitFixture) {
			post := f.ended(t, f.a1, notConfirmed, domain.PublishHandle{"session": "a session of the platform"}, nil)
			queued, err := f.store.QueuePost(f.ctx, post.ID, "ended", time.Now().UTC())
			if err != nil {
				t.Fatal(err)
			}
			f.a.answer = func(domain.PublishRequest) (*domain.PublishResult, error) {
				return &domain.PublishResult{Pending: true}, nil
			}
			p := NewProcessor(f.cfg, keepsHandles{f.store}, f.redis, testCreds(f.store, f.cipher, f.registry), f.registry, f.notif, f.logger)
			if err := p.publish(f.ctx, queued, true); err == nil || len(f.a.resumed) != 1 || len(f.a.started) != 0 {
				t.Fatalf("%v; asked %v, started %v", err, f.a.resumed, f.a.started)
			}
		}},
		"the platform is asked": {true, func(t *testing.T, f *limitFixture) {
			f.a.refuse(cut)
			f.publish(t, f.a1, nil)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newLimitFixture(t)
			for _, name := range []string{channelHold(*f.a1), platformHold(*f.a1)} {
				f.hold(t, name, time.Now().Add(-time.Second), "")
			}
			tc.run(t, f)
			f.a.accept()
			if next := f.publish(t, f.a2, nil); (next.Status == domain.PostStatusPublished) == tc.asked {
				t.Errorf("a post of another channel is %s %s", next.Status, next.LastErrorMessage)
			}
			if hold, err := f.redis.Enter(f.ctx, time.Minute, f.a1.OrganizationID, channelHold(*f.a1)); err != nil || hold.Stands() != tc.asked {
				t.Errorf("the next post of the channel waits until %s, %v", hold.Until, err)
			}
		})
	}
}

// keepsHandles is a store that does not let go of a publication.
type keepsHandles struct{ database.Store }

func (keepsHandles) DropPublishHandle(context.Context, string, string) error {
	return domain.ErrRunConflict
}

// Several loops ask before the first refusal. That is one refusal: the longest wait counts, and it does not grow.
func TestRefusedAtTheSameTime(t *testing.T) {
	const m = time.Minute
	for _, tc := range []struct{ other, own, want, next time.Duration }{
		{4 * m, m, 4 * m, 8 * m}, {4 * m, 4 * m, 4 * m, 8 * m}, {4 * m, 10 * m, 10 * m, 20 * m}, {3 * time.Hour, m, 3 * time.Hour, time.Hour},
	} {
		t.Run(fmt.Sprintf("%s and %s", tc.other, tc.own), func(t *testing.T) {
			f := newLimitFixture(t)
			f.a.answer = func(domain.PublishRequest) (*domain.PublishResult, error) {
				if err := f.redis.Hold(f.ctx, channelHold(*f.a1), redis.Hold{Until: time.Now().Add(tc.other), Reason: "of the other", Wait: tc.other}); err != nil {
					t.Error(err)
				}
				return nil, limitedFor(domain.LimitChannel, tc.own)
			}
			post := f.publish(t, f.a1, nil)
			if left := time.Until(*post.NextRetryAt); left > tc.want || left < tc.want-10*time.Second {
				t.Fatalf("tried again in %s, want %s", left, tc.want)
			}
			f.wantHeld(t, tc.want, channelHold(*f.a1))

			f.a.refuse(limitedFor(domain.LimitChannel, time.Second))
			f.over(t, channelHold(*f.a1))
			f.publish(t, f.a1, nil)
			f.wantHeld(t, tc.next, channelHold(*f.a1))
		})
	}
}

// One that was started before a hold and is refused near its end does not make the platform forget how long it was held.
func TestRefusedAtTheEndOfAHold(t *testing.T) {
	f := newLimitFixture(t)
	name := channelHold(*f.a1)
	f.a.answer = func(domain.PublishRequest) (*domain.PublishResult, error) {
		if err := f.redis.Hold(f.ctx, name, redis.Hold{Until: time.Now().Add(20 * time.Second), Wait: 32 * time.Minute}); err != nil {
			t.Error(err)
		}
		err := limitedFor(domain.LimitChannel, time.Second)
		return called("", err), err
	}
	f.publish(t, f.a1, nil)
	if last, err := f.redis.LastHold(f.ctx, name); err != nil || last.Wait != 32*time.Minute {
		t.Fatalf("%+v, %v", last, err)
	}
	f.wantHeld(t, time.Minute, name)
}

// Asked by a person, a platform that refuses still is asked again after the same wait: not every minute from then on, and
// not later with every click.
func TestAskedByAPersonInVain(t *testing.T) {
	f := newLimitFixture(t)
	f.a.refuse(limitedFor(domain.LimitChannel, time.Second))
	f.hold(t, channelHold(*f.a1), time.Now().Add(time.Hour), "")
	post := f.publish(t, f.a1, nil)
	if err := f.redis.Hold(f.ctx, channelHold(*f.a1), redis.Hold{Until: time.Now().Add(20 * time.Minute), Wait: 32 * time.Minute}); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		f.a.started = nil
		if wait := f.limitedProcessor().AskAgain(f.ctx, post, false); wait != nil {
			t.Fatalf("%+v", wait)
		}
		f.run(t, post)
		if len(f.a.started) != 1 {
			t.Fatalf("asked %d times", len(f.a.started))
		}
		f.wantHeld(t, 32*time.Minute, channelHold(*f.a1))
	}
	f.over(t, channelHold(*f.a1))
	f.run(t, post)
	f.wantHeld(t, time.Hour, channelHold(*f.a1))
}

// The operators hear once about a post that waits, as soon as that is for more than an hour after it was due.
func TestToldOnce(t *testing.T) {
	const m = time.Minute
	for _, tc := range []struct {
		name      string
		due       time.Duration // ago
		last      time.Duration // the time of the last try after the post was due; 0: this is the first one
		code      int
		wait      time.Duration
		wantsText bool
	}{
		{name: "59 minutes", due: 2 * m, wait: 57 * m},
		{name: "61 minutes", due: 2 * m, wait: 59 * m, wantsText: true},
		{name: "one short wait after another", due: 25 * m, last: 25 * m, code: 429, wait: m},
		{name: "the short waits add up", due: 59*m + 30*time.Second, last: 59*m + 30*time.Second, code: 429, wait: m, wantsText: true},
		{name: "told before", due: 90 * m, last: 80 * m, code: 429, wait: 3 * time.Hour},
		{name: "told before, tried in vain meanwhile", due: 90 * m, last: 80 * m, code: 503, wait: 3 * time.Hour, wantsText: true},
		{name: "a person has pressed the button", due: 0, last: 5 * time.Hour, code: 429, wait: 5 * time.Hour, wantsText: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLimitFixture(t)
			f.a.refuse(limitedFor(domain.LimitChannel, tc.wait))
			f.channel = f.a1
			post := f.postIn(t, domain.PostStatusScheduled, 0, dueAgo(tc.due))
			if tc.last > 0 {
				next := time.Now().UTC().Add(tc.last - tc.due)
				post = f.ended(t, f.a1, domain.RunFailure{NextRetryAt: &next, Code: tc.code}, nil, dueAgo(tc.due))
			}
			reason := ""
			if tc.wantsText {
				reason = limitOfA
			}
			f.wantWaiting(t, f.run(t, post), tc.wait, reason)
		})
	}
}

// A wait longer than a day would never fit into the 24 hours, so it ends the post.
func TestLimitBeyondTheDay(t *testing.T) {
	f := newLimitFixture(t)
	f.a.refuse(limitedFor(domain.LimitChannel, 72*time.Hour))
	post := f.publish(t, f.a1, nil)
	f.wantAttempt(t, post.ID, attempt{status: "FAILED", code: 429, message: "no more today", logs: []string{"START 0 7"},
		texts: []string{"❌ Đăng lỗi · a1\nKhâu: START\nLý do: " + limitOfA}})
	f.wantHeld(t, 24*time.Hour, channelHold(*f.a1))
	if post.WaitingUntil() != nil {
		t.Fatal("a post that has failed for good waits")
	}
}

// A post waits for at most 24 hours after it was due. Then, and where the due scan would never take it again, it fails.
func TestHowLongAPostWaits(t *testing.T) {
	const final = "❌ Đăng lỗi · a1\nKhâu: Kiểm tra kết nối Kênh\nLý do: hết lượt hôm nay"
	now := time.Now().UTC()
	for _, tc := range []struct {
		name    string
		change  func(*domain.Post)
		retries int
		earlier *domain.RunFailure
		waits   bool
		tail    string
	}{
		{name: "tried again just within the day", change: dueAgo(21*time.Hour + 59*time.Minute), waits: true},
		{name: "tried again after more than a day", change: dueAgo(22*time.Hour + time.Minute)},
		{name: "due long ago, approved an hour ago", waits: true, change: func(p *domain.Post) {
			at := now.Add(-time.Hour)
			p.ScheduledAt, p.ReviewedAt, p.ReviewedBy = now.Add(-48*time.Hour), &at, "someone"
		}},
		{name: "approved two days before it was due", waits: true, change: func(p *domain.Post) {
			at := now.Add(-48 * time.Hour)
			p.ScheduledAt, p.ReviewedAt, p.ReviewedBy = now.Add(-time.Minute), &at, "someone"
		}},
		{name: "no attempt left", retries: 3, tail: "\nĐã thử 3 lần"},
		{name: "unknown outcome before", earlier: &domain.RunFailure{RetryCount: 1, OutcomeUnknown: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLimitFixture(t)
			f.hold(t, channelHold(*f.a1), now.Add(2*time.Hour), "hết lượt hôm nay")
			f.channel = f.a1
			post := f.postIn(t, domain.PostStatusScheduled, tc.retries, tc.change)
			if tc.earlier != nil {
				post = f.ended(t, f.a1, *tc.earlier, nil, tc.change)
			}
			got := f.run(t, post)
			if len(f.a.started) != 0 {
				t.Fatal("the platform was asked")
			}
			if tc.waits {
				f.wantWaiting(t, got, 2*time.Hour, "hết lượt hôm nay")
				return
			}
			if got.NextRetryAt != nil || got.Status != domain.PostStatusFailed || !slices.Equal(f.texts, []string{final + tc.tail}) {
				t.Fatalf("the post did not end: %s, next %v, %q", got.Status, got.NextRetryAt, f.texts)
			}
		})
	}
}

// While its channel is held a post costs nothing: its token is not even read. A post the platform has taken goes on, and
// a disconnected channel is reported at once.
func TestHeldChannel(t *testing.T) {
	f := newLimitFixture(t)
	f.hold(t, channelHold(*f.a1), time.Now().Add(30*time.Minute), "kênh đầy")
	working, broken := *f.a1, *f.a1
	broken.EncryptedAccessToken = "not a token"
	if _, err := f.store.UpsertChannel(f.ctx, &broken); err != nil {
		t.Fatal(err)
	}
	post := f.publish(t, f.a1, nil)
	f.wantWaiting(t, post, 30*time.Minute, "")
	if want := "kênh đầy (Throttled: BusyA takes no further post until " + post.NextRetryAt.UTC().Format(time.RFC3339) + ")"; post.LastErrorMessage != want {
		t.Errorf("stored %q, want %q", post.LastErrorMessage, want)
	}

	if _, err := f.store.UpsertChannel(f.ctx, &working); err != nil {
		t.Fatal(err)
	}
	open := f.ended(t, f.a1, domain.RunFailure{RetryCount: 1}, domain.PublishHandle{"session": "a session of the platform"}, nil)
	if got := f.run(t, open); got.Status != domain.PostStatusPublished || !slices.Equal(f.a.resumed, []string{"a1"}) || len(f.a.started) != 0 {
		t.Fatalf("%s; continued %v, started %v", got.Status, f.a.resumed, f.a.started)
	}

	if err := f.store.UpdateChannelTokenStatus(f.ctx, f.a1.ID, domain.TokenStatusExpired, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := f.publish(t, f.a1, nil); got.LastErrorCode != 190 || got.NextRetryAt != nil || len(f.texts) != 1 {
		t.Fatalf("disconnected: code %d, next %v, %q", got.LastErrorCode, got.NextRetryAt, f.texts)
	}
}

// Facebook declares no limits: its posts are not looked up in Redis, and nothing there can stop them.
func TestPlatformWithoutLimitsIsNeverHeld(t *testing.T) {
	f := newLimitFixture(t)
	f.use(t, stubPlatform{errors.New("asked")})
	enc, _ := f.cipher.Encrypt("token")
	channel, err := f.store.UpsertChannel(f.ctx, &domain.Channel{Platform: "TESTPLAT", ExternalID: "s1", Name: "s1", EncryptedAccessToken: enc, TokenStatus: domain.TokenStatusActive, IsActive: true})
	if err != nil {
		t.Fatal(err)
	}
	f.hold(t, channelHold(*channel), time.Now().Add(time.Hour), "")
	f.hold(t, platformHold(*channel), time.Now().Add(time.Hour), "")
	if post := f.publish(t, channel, nil); post.WaitingUntil() != nil {
		t.Fatalf("the post waits: %s", post.LastErrorMessage)
	}
}

// A limit after the platform has taken the post lets only this one wait. It uses up no attempt, and the next try goes on
// with the same publication.
func TestLimitOfAnOpenPublication(t *testing.T) {
	f := newLimitFixture(t)
	busy := limitedFor(domain.LimitPlatform, 5*time.Hour)
	f.a.answer = func(req domain.PublishRequest) (*domain.PublishResult, error) {
		if len(req.Handle) == 0 {
			if err := req.SaveHandle(domain.PublishHandle{"session": "a session of the platform"}); err != nil {
				return nil, err
			}
		}
		return nil, busy
	}
	post := f.publish(t, f.a1, nil)
	f.wantWaiting(t, post, 5*time.Hour, limitOfA)
	f.wantHeld(t, 0, platformHold(*f.a1), channelHold(*f.a1))
	if !post.HasPublishHandle() {
		t.Fatal("the publication is forgotten")
	}
	f.a.accept()
	if got := f.run(t, post); got.Status != domain.PostStatusPublished || !slices.Equal(f.a.resumed, []string{"a1"}) || !slices.Equal(f.a.started, []string{"a1"}) {
		t.Fatalf("%s; started %v, continued %v", got.Status, f.a.started, f.a.resumed)
	}

	// Too late: nobody knows what the platform makes of what it has.
	f.a.refuse(busy)
	late := f.run(t, f.ended(t, f.a1, domain.RunFailure{RetryCount: 1}, domain.PublishHandle{"session": "s"}, dueAgo(20*time.Hour)))
	if want := []string{"⚠️ Chưa rõ đã đăng hay chưa · a1\nLý do: " + limitOfA + "\nKiểm tra Kênh trước khi đăng lại"}; !slices.Equal(f.texts, want) || late.NextRetryAt != nil || !late.HasPublishHandle() || late.RetryCount != 1 {
		t.Fatalf("operators read %q, next %v, retries %d", f.texts, late.NextRetryAt, late.RetryCount)
	}
}

// The later an open publication is, the less often it is asked about, but at least every hour.
func TestLimitedOpenPublicationWaitsLonger(t *testing.T) {
	const m = time.Minute
	for name, tc := range map[string]struct{ asks, late, want time.Duration }{
		"on time":              {m, 0, m},
		"late":                 {m, 25 * m, 25 * m},
		"very late":            {m, 5 * time.Hour, time.Hour},
		"the platform decides": {3 * time.Hour, 25 * m, 3 * time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			f := newLimitFixture(t)
			f.a.refuse(limitedFor(domain.LimitPlatform, tc.asks))
			post := f.run(t, f.ended(t, f.a1, domain.RunFailure{RetryCount: 1}, domain.PublishHandle{"session": "a session of the platform"}, dueAgo(tc.late)))
			if post.NextRetryAt == nil {
				t.Fatalf("%s: does not wait", post.Status)
			}
			if left := time.Until(*post.NextRetryAt); left > tc.want+time.Second || left < tc.want-10*time.Second {
				t.Fatalf("asked again in %s, want %s", left, tc.want)
			}
		})
	}
}

// Every workspace reads the reason of a limit of the whole platform. It must not hold a value of the publish handle, even
// if the adapter puts one into its words.
func TestReasonOfALimitHoldsNoSecret(t *testing.T) {
	f := newLimitFixture(t)
	const address = "https://upload.example/session/0123456789?token=abcdef"
	f.a.answer = func(req domain.PublishRequest) (*domain.PublishResult, error) {
		if err := req.SaveHandle(domain.PublishHandle{"upload_url": address}); err != nil {
			t.Error(err)
		}
		return &domain.PublishResult{Dead: true}, limitError{limit: domain.Limit{Scope: domain.LimitPlatform, Wait: 3 * time.Hour}, text: "hết lượt: " + address}
	}
	f.wantWaiting(t, f.publish(t, f.a1, nil), 3*time.Hour, "hết lượt: [redacted]")
	if hold, err := f.redis.Held(f.ctx, platformHold(*f.a1)); err != nil || hold.Reason != "hết lượt: [redacted]" {
		t.Fatalf("%+v, %v", hold, err)
	}
}

// A publication that the platform has given up because of a limit is started again when the limit is over.
func TestLimitThatEndsAPublication(t *testing.T) {
	f := newLimitFixture(t)
	f.a.answer = func(req domain.PublishRequest) (*domain.PublishResult, error) {
		return &domain.PublishResult{Dead: true}, limitedFor(domain.LimitChannel, 3*time.Hour)
	}
	post := f.run(t, f.ended(t, f.a1, domain.RunFailure{}, domain.PublishHandle{"session": "s"}, nil))
	f.wantWaiting(t, post, 3*time.Hour, limitOfA)
	f.wantHeld(t, 3*time.Hour, channelHold(*f.a1))
	if post.HasPublishHandle() {
		t.Fatal("the dead publication is kept")
	}
	f.over(t, channelHold(*f.a1))
	f.a.accept()
	if got := f.run(t, post); got.Status != domain.PostStatusPublished || !slices.Equal(f.a.started, []string{"a1"}) {
		t.Fatalf("%s; started %v", got.Status, f.a.started)
	}
}

// A limited error without a limit is an ordinary one.
func TestLimitedErrorWithoutALimit(t *testing.T) {
	f := newLimitFixture(t)
	f.a.refuse(limitedFor(domain.LimitChannel, 0))
	post := f.publish(t, f.a1, nil)
	f.wantAttempt(t, post.ID, attempt{status: "FAILED", retries: 1, next: time.Minute, code: 7, message: "no more today", logs: []string{"START 0 7"}})
}

const shareOfA = "workspace đã dùng hết lượt đăng BusyA hôm nay"

func TestWorkspaceShare(t *testing.T) {
	f := newLimitFixture(t)
	quota := &sharingPlatform{busyPlatform: f.a, share: 3, period: "2026-12-25", ends: time.Now().Add(3 * time.Hour)}
	f.use(t, quota, f.b)
	f.a.refuse(errors.New("refused")) // the platform counts it, so it counts here
	if post := f.publish(t, f.a1, nil); post.WaitingUntil() != nil {
		t.Fatal("an ordinary refusal lets the post wait")
	}
	f.a.accept()
	open := f.ended(t, f.a1, domain.RunFailure{RetryCount: 1}, domain.PublishHandle{"session": "s"}, nil)
	if got := f.run(t, open); got.Status != domain.PostStatusPublished {
		t.Fatalf("continuing: %s", got.Status) // counts nothing
	}
	for range 2 {
		if post := f.publish(t, f.a1, nil); post.Status != domain.PostStatusPublished {
			t.Fatalf("within the share: %s %s", post.Status, post.LastErrorMessage)
		}
	}
	post := f.publish(t, f.a2, nil)
	f.wantWaiting(t, post, 3*time.Hour, shareOfA)
	if n, err := f.redis.Share(f.ctx, "A:2026-12-25:"+f.a1.OrganizationID); err != nil || n != 3 {
		t.Errorf("counted %d, %v, want the 3 that were started", n, err)
	}
	quota.share = 4 // raised by an operator
	if post = f.run(t, post); post.Status != domain.PostStatusPublished {
		t.Errorf("a raised share: %s %s", post.Status, post.LastErrorMessage)
	}
	post = f.publish(t, f.a2, nil)
	f.wantWaiting(t, post, 3*time.Hour, shareOfA)
	if want := shareOfA + " (Throttled: the workspace has used up its share of BusyA until " + quota.ends.UTC().Format(time.RFC3339) + ")"; post.LastErrorMessage != want {
		t.Errorf("stored %q, want %q", post.LastErrorMessage, want)
	}
	open = f.ended(t, f.a1, domain.RunFailure{RetryCount: 1}, domain.PublishHandle{"session": "s"}, nil)
	if got := f.run(t, open); got.Status != domain.PostStatusPublished {
		t.Fatalf("an open publication waits for the share: %s", got.Status)
	}
	if post := f.publish(t, f.b1, nil); post.Status != domain.PostStatusPublished {
		t.Fatalf("a platform without a shared quota: %s", post.Status)
	}
	f.wantHeld(t, 0, platformHold(*f.a1), channelHold(*f.a2)) // other workspaces go on

	f.elsewhere(t, func(theirs *domain.Channel) {
		if post := f.publish(t, theirs, nil); post.Status != domain.PostStatusPublished {
			t.Fatalf("another workspace: %s %s", post.Status, post.LastErrorMessage)
		}
	})

	quota.period, quota.ends = "2026-12-26", time.Now().Add(27*time.Hour)
	if post := f.publish(t, f.a1, nil); post.Status != domain.PostStatusPublished {
		t.Fatalf("the next period: %s %s", post.Status, post.LastErrorMessage)
	}
}

// A post that never gets to its platform uses up nothing.
func TestShareCountsStartsOnly(t *testing.T) {
	f := newLimitFixture(t)
	f.a.ownMedia = true
	f.use(t, &sharingPlatform{busyPlatform: f.a, share: 1, period: "p", ends: time.Now().Add(time.Hour)})
	f.channel = f.a1
	p := f.limitedProcessor().WithMedia(clipShelf())
	if err := p.ProcessPostByID(f.ctx, f.postIn(t, domain.PostStatusScheduled, 0, clip(clipURL)).ID); !errors.Is(err, domain.ErrMediaNotFound) {
		t.Fatalf("without its file: %v", err)
	}
	broken, err := f.store.UpsertChannel(f.ctx, &domain.Channel{Platform: "A", ExternalID: "a3", Name: "a3", EncryptedAccessToken: "broken", TokenStatus: domain.TokenStatusActive, IsActive: true})
	if err != nil {
		t.Fatal(err)
	}
	f.channel = broken
	var corrupt *credentials.CorruptError
	if err := p.ProcessPostByID(f.ctx, f.postIn(t, domain.PostStatusScheduled, 0, nil).ID); !errors.As(err, &corrupt) {
		t.Fatalf("without a token: %v", err)
	}
	f.channel = f.a1
	for range 2 { // the second one is beyond the share
		if err := p.ProcessPostByID(f.ctx, f.postIn(t, domain.PostStatusScheduled, 0, nil).ID); len(f.a.started) != 1 {
			t.Fatalf("%d starts, %v", len(f.a.started), err)
		}
	}
}

// The counter outlives its period, so that a clock that is a little behind does not start it again.
func TestHowLongAShareIsCounted(t *testing.T) {
	now := time.Now()
	if got := (share{ends: now.Add(3 * time.Hour)}).counted(now); got != 27*time.Hour {
		t.Fatal(got)
	}
}

// Without Redis nothing is held and nothing is counted, and the platform decides for itself.
func TestLimitsWithoutRedis(t *testing.T) {
	f := newLimitFixture(t)
	f.redis = redis.NewClient("127.0.0.1:1", "", 0)
	f.use(t, &sharingPlatform{busyPlatform: f.a, share: 0, period: "p", ends: time.Now().Add(time.Hour)}, f.b)
	post := f.publish(t, f.a1, nil)
	if post.Status != domain.PostStatusPublished {
		t.Fatalf("%s %s", post.Status, post.LastErrorMessage)
	}
	f.a.refuse(limitedFor(domain.LimitPlatform, 2*time.Hour))
	f.wantWaiting(t, f.publish(t, f.a1, nil), 2*time.Hour, limitOfA)
}

// What a person who wants a post published now can and cannot change.
func TestAskAgain(t *testing.T) {
	ends := time.Unix(time.Now().Add(3*time.Hour).Unix(), 0).UTC()
	for _, tc := range []struct {
		name     string
		channel  bool // held
		platform bool
		used     int // of a share of 2
		handle   bool
		anew     bool
		want     *Wait
		released bool
	}{
		{name: "nothing is held", released: true},
		{name: "channel", channel: true, released: true},
		{name: "platform", channel: true, platform: true, want: &Wait{ends, "hết lượt hôm nay"}},
		{name: "one left", channel: true, used: 1, released: true},
		{name: "share used", channel: true, used: 2, want: &Wait{ends, shareOfA}},
		{name: "open publication", channel: true, platform: true, used: 2, handle: true},
		{name: "open publication given up", channel: true, handle: true, anew: true, released: true},
		{name: "open publication given up, platform", channel: true, platform: true, handle: true, anew: true, want: &Wait{ends, "hết lượt hôm nay"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLimitFixture(t)
			f.use(t, &sharingPlatform{busyPlatform: f.a, share: 2, period: "p", ends: ends})
			if tc.channel {
				f.hold(t, channelHold(*f.a1), time.Now().Add(5*time.Hour), "kênh")
			}
			if tc.platform {
				f.hold(t, platformHold(*f.a1), ends, "hết lượt hôm nay")
			}
			for range tc.used {
				if _, err := f.redis.TakeShare(f.ctx, "A:p:"+f.a1.OrganizationID, 100, time.Hour); err != nil {
					t.Fatal(err)
				}
			}
			var handle domain.PublishHandle
			if tc.handle {
				handle = domain.PublishHandle{"session": "s"}
			}
			post, err := f.store.GetPostByID(f.ctx, f.ended(t, f.a1, domain.RunFailure{}, handle, nil).ID)
			if err != nil {
				t.Fatal(err)
			}
			got := f.limitedProcessor().AskAgain(f.ctx, post, tc.anew)
			if (got == nil) != (tc.want == nil) || got != nil && *got != *tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
			if hold, _ := f.redis.Held(f.ctx, channelHold(*f.a1)); hold.Until.IsZero() != (tc.released || !tc.channel) {
				t.Fatalf("the channel is held until %s", hold.Until)
			}
			if n, _ := f.redis.Share(f.ctx, "A:p:"+f.a1.OrganizationID); n != tc.used {
				t.Fatalf("asking has used the share: %d", n)
			}
		})
	}
	t.Run("without Redis", func(t *testing.T) {
		f := newLimitFixture(t)
		f.redis = redis.NewClient("127.0.0.1:1", "", 0)
		f.use(t, &sharingPlatform{busyPlatform: f.a, share: 2, period: "p", ends: ends})
		f.channel = f.a1
		if got := f.limitedProcessor().AskAgain(f.ctx, f.postIn(t, domain.PostStatusScheduled, 0, nil), false); got != nil {
			t.Fatalf("got %+v", got)
		}
	})
}

// A person's post does not wait for another one that asks. Without an attempt left it could not even wait.
func TestAskAgainWhileAnotherOneAsks(t *testing.T) {
	f := newLimitFixture(t)
	f.hold(t, platformHold(*f.a1), time.Now().Add(-time.Second), "")
	pressed := f.ended(t, f.a2, domain.RunFailure{RetryCount: 3, Code: 7, Message: "refused"}, nil, nil)
	f.a.answer = func(domain.PublishRequest) (*domain.PublishResult, error) {
		if len(f.a.started) > 1 {
			return called("v2", nil), nil
		}
		if wait := f.limitedProcessor().AskAgain(f.ctx, pressed, false); wait != nil {
			t.Errorf("has to wait: %+v", wait)
		}
		if got := f.run(t, pressed); got.Status != domain.PostStatusPublished {
			t.Errorf("%s: %s", got.Status, got.LastErrorMessage)
		}
		return called("v1", nil), nil
	}
	if post := f.publish(t, f.a1, nil); post.Status != domain.PostStatusPublished || len(f.a.started) != 2 {
		t.Fatalf("%s after %d starts", post.Status, len(f.a.started))
	}
}

// Another due post takes the turn between the press and the run of the pressed one. That one goes on beside it if it could
// not wait, unless there is a hold. It does not give the turn away: it has not had it.
func TestPressedWhileAnotherOneAsks(t *testing.T) {
	for name, tc := range map[string]struct {
		end    domain.RunFailure
		handle domain.PublishHandle
		waits  bool
	}{
		"an attempt left":           {domain.RunFailure{RetryCount: 1, Code: 7, Message: "refused"}, nil, true},
		"no attempt left":           {domain.RunFailure{RetryCount: 3, Code: 7, Message: "refused"}, nil, false},
		"it may be public":          {domain.RunFailure{RetryCount: 1, OutcomeUnknown: true, Message: "outcome unknown: cut"}, nil, false},
		"sent again, not confirmed": {notConfirmed, domain.PublishHandle{"id": "first"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newLimitFixture(t)
			platform := platformHold(*f.a1)
			turn := func(free bool) {
				t.Helper()
				if hold, err := f.redis.Enter(f.ctx, time.Minute, f.a1.OrganizationID, platform); err != nil || hold.Stands() == free {
					t.Fatalf("the turn is taken until %s, %v", hold.Until, err)
				}
			}
			run := func(post *domain.Post, start *domain.PublishResult, err error) *domain.Post {
				t.Helper()
				f.a.started = nil
				f.a.answer = func(req domain.PublishRequest) (*domain.PublishResult, error) {
					if len(req.Handle) > 0 {
						return &domain.PublishResult{Pending: true}, nil // the platform still does not confirm it
					}
					return start, err
				}
				if tc.handle != nil {
					return f.sendAgain(t, f.limitedProcessor(), post.ID)
				}
				return f.run(t, post)
			}
			f.hold(t, platform, time.Now().Add(-time.Second), "hết lượt")
			pressed := f.ended(t, f.a2, tc.end, tc.handle, nil)
			if wait := f.limitedProcessor().AskAgain(f.ctx, pressed, tc.end.OutcomeUnknown || tc.handle != nil); wait != nil {
				t.Fatalf("has to wait: %+v", wait)
			}
			turn(true)
			run(pressed, nil, errors.New("a mistake in the post"))
			turn(false)
			post := run(f.ended(t, f.a2, tc.end, tc.handle, nil), called("v1", nil), nil)
			if (post.Status == domain.PostStatusPublished) == tc.waits || (post.WaitingUntil() != nil) != tc.waits {
				t.Fatalf("%s: %s", post.Status, post.LastErrorMessage)
			}
			f.hold(t, platform, time.Now().Add(time.Hour), "hết lượt")
			post = run(f.ended(t, f.a2, tc.end, tc.handle, nil), called("v1", nil), nil)
			if post.Status != domain.PostStatusFailed || post.MayGiveUp() != (tc.handle != nil) || (post.LastErrorCode == domain.ErrorCodeLimited) == (tc.handle != nil) || len(f.a.started) != 0 {
				t.Fatalf("held: %s: %s after %d starts", post.Status, post.LastErrorMessage, len(f.a.started))
			}
		})
	}
}

func TestPollPause(t *testing.T) {
	p := newLimitFixture(t).limitedProcessor()
	for _, tc := range []struct {
		waited time.Duration
		err    error
		want   time.Duration
	}{
		{0, nil, 30 * time.Second},
		{0, errors.New("anything"), 30 * time.Second},
		{0, limitedFor(domain.LimitChannel, time.Second), 30 * time.Second},
		{0, limitedFor(domain.LimitChannel, 5*time.Minute), 5 * time.Minute},
		{0, limitedFor(domain.LimitPlatform, 9*time.Hour), time.Hour},
		{2 * time.Hour, limitedFor(domain.LimitChannel, 5*time.Minute), 10 * time.Minute},
		{2 * time.Hour, limitedFor(domain.LimitChannel, 0), 10 * time.Minute},
		{0, fmt.Errorf("status: %w", limitedFor(domain.LimitChannel, 5*time.Minute)), 5 * time.Minute},
	} {
		if got := p.pollPause(tc.waited, tc.err); got != tc.want {
			t.Errorf("after %s, %v: %s, want %s", tc.waited, tc.err, got, tc.want)
		}
	}
}
