package database_test

import (
	"context"
	"errors"
	"fmt"
	"html"
	"maps"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/app/credentials"
	"github.com/TruongHoang2004/PostPilot/internal/crypto"
	"github.com/TruongHoang2004/PostPilot/internal/database"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/worker"
)

// Platforms that finish a publication later: what each answer of the platform makes of the post, and who is asked when.

const noticeLost = "❌ Account mất kết nối"

var secretHandle = domain.PublishHandle{"publish_id": "secret-1", "upload_url": "https://up.test/v?key=a&b=c d",
	"session_url": "https://up.test/sessions/session-5-long?token=token-6-long&sig=QUJD+token-7/x==", "part_url": "https://up.test/parts/a%2Fsession-8-long"}

// reply builds a script that answers with one step.
func reply(result domain.PublishResult, err error) publishScript {
	return func(context.Context, domain.PublishRequest, func() string) (*domain.PublishResult, error) {
		r := result
		r.Steps = []domain.PublishStepOutcome{{Action: "ASK", HTTPStatus: 200, Error: err}}
		return &r, err
	}
}

// saving stores a handle before it answers.
func saving(handle domain.PublishHandle, then publishScript) publishScript {
	return func(ctx context.Context, req domain.PublishRequest, accept func() string) (*domain.PublishResult, error) {
		if err := req.SaveHandle(handle); err != nil && len(handle) != 0 {
			return &domain.PublishResult{Steps: []domain.PublishStepOutcome{{Action: "ASK", Error: err}}}, err
		}
		return then(ctx, req, accept)
	}
}

var (
	stillWorking = reply(domain.PublishResult{Pending: true}, nil)
	isOut        = reply(domain.PublishResult{ExternalPostID: "ext"}, nil)
	outWithoutID = reply(domain.PublishResult{PublishedWithoutID: true}, nil)
	forgotten    = reply(domain.PublishResult{}, fmt.Errorf("status: %w", domain.ErrOutcomeUnknown))
	reset        = reply(domain.PublishResult{}, errors.New("connection reset"))
)

func died(err error) publishScript { return reply(domain.PublishResult{Dead: true}, err) }

// ends is every column a run or a poll writes.
type ends struct {
	status  string
	retries int
	retryIn time.Duration // 0: no planned retry
	code    int
	message string
	handle  bool // still stored
	unknown bool
	notice  string
	pollIn  time.Duration // of AWAITING_PLATFORM
}

func (w *world) wantEnd(id string, want ends) {
	w.t.Helper()
	p := w.read(id)
	got := ends{status: p.Status, retries: p.RetryCount, code: p.LastErrorCode, message: p.LastErrorMessage, handle: p.HasPublishHandle(), unknown: p.OutcomeUnknown, notice: strings.Join(w.site.notices, "|")}
	near := func(d, want time.Duration) time.Duration {
		if (d - want).Abs() < 5*time.Second {
			return want
		}
		return d
	}
	if p.NextRetryAt != nil {
		got.retryIn = near(time.Until(*p.NextRetryAt), want.retryIn)
	}
	if _, next, waits := w.awaiting(id); waits != (p.Status == domain.PostStatusAwaitingPlatform) {
		w.t.Errorf("%s although waiting is %v", p.Status, waits)
	} else if waits {
		got.pollIn = near(next, want.pollIn)
	}
	if got != want {
		w.t.Fatalf("\n got %+v\nwant %+v", got, want)
	}
}

// sealed is the stored form of a handle for the post.
func (w *world) sealed(post *domain.Post, handle domain.PublishHandle) string {
	w.t.Helper()
	sealed, err := w.service(w.store).SealHandle(w.ctx, post, handle)
	if err != nil {
		w.t.Fatal(err)
	}
	return sealed
}

// sendNow publishes a FAILED or SCHEDULED post the way publish-now does.
func (w *world) sendNow(p *process, id string) error {
	w.t.Helper()
	queued, err := w.store.QueuePost(w.ctx, id, w.read(id).PublishRun, time.Now().UTC())
	if err != nil {
		w.t.Fatal(err)
	}
	return p.PublishDirect(w.ctx, queued)
}

// waiting is a post in AWAITING_PLATFORM whose platform has to be asked now.
func (w *world) waiting(change func(*domain.Post)) *domain.Post {
	w.t.Helper()
	post := w.duePost(w.page, change)
	if post.Status == domain.PostStatusPendingApproval {
		w.approve(post.ID)
	}
	w.hold(post.ID, w.sealed(post, secretHandle)) // first: a started worker may ask as soon as the post waits
	w.force(post.ID, domain.PostStatusAwaitingPlatform, "run", false)
	return w.read(post.ID)
}

func (w *world) approve(id string) {
	w.t.Helper()
	if _, err := w.store.ReviewPost(w.ctx, id, domain.TenantFromContext(w.ctx).UserID, domain.ApprovalActionApproved, ""); err != nil {
		w.t.Fatal(err)
	}
}

// T2, first table: every row that needs a platform with a handle. The other rows are in internal/worker.
func TestResultsOfARunWithAHandle(t *testing.T) {
	const failed, unsure = domain.PostStatusFailed, "outcome unknown: "
	for name, tc := range map[string]struct {
		retries int  // before the run
		unknown bool // before the run
		held    bool // a handle is stored before the run
		page    func(w *world) *domain.Channel
		change  func(w *world)
		answer  publishScript
		want    ends
	}{
		"1 id":                    {retries: 1, unknown: true, answer: saving(secretHandle, isOut), want: ends{status: domain.PostStatusPublished, retries: 1, notice: noticePublished}},
		"2 out without id":        {retries: 1, unknown: true, answer: saving(secretHandle, outWithoutID), want: ends{status: domain.PostStatusPublished, retries: 1, handle: true, notice: noticePublished}},
		"3 outcome unknown":       {answer: saving(secretHandle, forgotten), want: ends{status: failed, retries: 1, message: unsure + "status: publication outcome unknown", unknown: true, notice: noticeUnknown}},
		"3 handle not saved":      {answer: saving(domain.PublishHandle{}, reset), want: ends{status: failed, retries: 1, message: unsure + "connection reset", unknown: true, notice: noticeUnknown}},
		"3 pending, no handle":    {answer: stillWorking, want: ends{status: failed, retries: 1, message: unsure + "the platform is working on the post, but nothing identifies the publication", unknown: true, notice: noticeUnknown}},
		"4 pending":               {retries: 1, answer: saving(secretHandle, stillWorking), want: ends{status: domain.PostStatusAwaitingPlatform, retries: 1, handle: true, pollIn: 30 * time.Second}},
		"4 pending again":         {retries: 3, held: true, answer: stillWorking, want: ends{status: domain.PostStatusAwaitingPlatform, retries: 3, handle: true, pollIn: 30 * time.Second}},
		"5 dead, worth a retry":   {answer: saving(secretHandle, died(refusal{code: 7, retryable: true})), want: ends{status: failed, retries: 1, retryIn: time.Minute, code: 7, message: "refused (7)"}},
		"5 dead for good":         {held: true, answer: died(refusal{code: 8}), want: ends{status: failed, retries: 1, code: 8, message: "refused (8)", notice: noticeFailed}},
		"5 dead, last attempt":    {retries: 2, held: true, answer: died(refusal{code: 7, retryable: true}), want: ends{status: failed, retries: 3, code: 7, message: "refused (7)", notice: noticeFailed}},
		"5 dead, unknown before":  {unknown: true, held: true, answer: died(refusal{code: 7, retryable: true}), want: ends{status: failed, retries: 1, code: 7, message: "refused (7)", unknown: true, notice: noticeFailed}},
		"5 dead without a reason": {held: true, answer: died(nil), want: ends{status: failed, retries: 1, message: "the platform ended the publication", notice: noticeFailed}},
		"6 network":               {retries: 1, answer: saving(secretHandle, reset), want: ends{status: failed, retries: 2, retryIn: 5 * time.Minute, message: "connection reset", handle: true}},
		"6 refusal":               {held: true, answer: reply(domain.PublishResult{}, refusal{code: 9}), want: ends{status: failed, retries: 1, retryIn: time.Minute, code: 9, message: "refused (9)", handle: true}},
		"6 nothing public":        {held: true, answer: reply(domain.PublishResult{}, domain.NothingPublic(errors.New("dial"))), want: ends{status: failed, retries: 1, retryIn: time.Minute, message: "dial", handle: true}},
		"6 last attempt":          {retries: 2, held: true, answer: reset, want: ends{status: failed, retries: 3, message: "connection reset", handle: true, notice: noticeUnknown}},
		"6 unknown before":        {unknown: true, held: true, answer: reset, want: ends{status: failed, retries: 1, message: "connection reset", handle: true, unknown: true, notice: noticeUnknown}},
		"6 token refused for good": {held: true, answer: reply(domain.PublishResult{}, refusal{code: 190, token: true}),
			want: ends{status: failed, retries: 1, code: 190, message: "refused (190)", handle: true, notice: noticeFailed}},
		"6 token refused, renewed": {held: true, page: refreshable, answer: reply(domain.PublishResult{}, refusal{code: 11, token: true}),
			want: ends{status: failed, retries: 1, retryIn: time.Minute, code: 11, message: "refused (11)", handle: true}},
		"6 token refused, connection gone": {held: true, page: refreshable, answer: reply(domain.PublishResult{}, refusal{code: 11, token: true}),
			change: func(w *world) {
				w.platform.answer = func(int) (*domain.TokenGrant, error) { return nil, domain.ErrRefreshRejected }
			},
			want: ends{status: failed, retries: 1, code: 190, message: credentials.ErrChannelDisconnected.Error(), handle: true, notice: noticeFailed}},
		"wrong key":              {held: true, change: wrongKey, answer: isOut, want: ends{status: failed, retries: 1, retryIn: time.Minute, message: credentials.ErrHandleUnreadable.Error(), handle: true}},
		"wrong key, refresh due": {held: true, page: refreshDue, change: wrongKey, answer: isOut, want: ends{status: failed, retries: 1, retryIn: time.Minute, message: credentials.ErrHandleUnreadable.Error(), handle: true}},
		"over the limit": {held: true, change: func(w *world) {
			if err := w.queue.SaveChannelRateLimit(w.ctx, w.page.RateLimitKey(), domain.RateLimitUsage{CallCount: 95}); err != nil {
				w.t.Fatal(err)
			}
		}, answer: isOut, want: ends{status: failed, retryIn: 5 * time.Minute, code: 32, message: "Throttled: Channel rate-limit usage is 95% (threshold 80%), delayed 5m", handle: true}},
		"over the limit, last attempt": {retries: 3, held: true, change: func(w *world) {
			if err := w.queue.SaveChannelRateLimit(w.ctx, w.page.RateLimitKey(), domain.RateLimitUsage{CallCount: 95}); err != nil {
				w.t.Fatal(err)
			}
		}, answer: isOut, want: ends{status: failed, retries: 3, code: 32, message: "Throttled: Channel rate-limit usage is 95% (threshold 80%), delayed 5m", handle: true, notice: noticeUnknown}},
		"disconnected": {held: true, change: func(w *world) { disconnect(w, "") }, answer: isOut,
			want: ends{status: failed, code: 190, message: "channel Shop A (page) is inactive or token status is EXPIRED", handle: true, notice: noticeFailed}},
	} {
		t.Run(name, func(t *testing.T) {
			onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
				w := newWorld(t)
				if tc.page != nil {
					w.page = tc.page(w)
				}
				post := w.duePost(w.page, nil)
				w.planned(post.ID, tc.retries, nil)
				w.force(post.ID, domain.PostStatusFailed, "before", tc.unknown)
				if tc.held {
					w.hold(post.ID, w.sealed(post, secretHandle))
				}
				if tc.change != nil {
					tc.change(w)
				}
				w.site.publish = tc.answer
				_ = w.sendNow(w.healthy(), post.ID)
				want := tc.want
				want.message = strings.Replace(want.message, "(page)", "("+w.page.ExternalID+")", 1)
				w.wantEnd(post.ID, want)
				if tc.held && len(w.site.requests) > 0 && w.site.requests[0].Handle["publish_id"] != "secret-1" {
					t.Fatalf("the run did not go on with the open publication: %v", w.site.requests[0].Handle)
				}
				if ch := w.load(w.page.ID); strings.HasPrefix(name, "wrong key") && ch.TokenStatus != domain.TokenStatusActive {
					t.Fatalf("a wrong key disconnected the channel: %s", ch.TokenStatus)
				}
			})
		})
	}
}

// A post that is out without an id cannot be commented on, and there is no link to it.
func TestPublishedWithoutAnID(t *testing.T) {
	onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		for name, send := range map[string]func(w *world, p *process) string{
			"run": func(w *world, p *process) string {
				id := w.duePost(w.page, func(p *domain.Post) { p.Comments = []domain.PostComment{{Content: "one"}} }).ID
				_ = w.sendNow(p, id)
				return id
			},
			"poll": func(w *world, p *process) string {
				id := w.waiting(func(p *domain.Post) { p.Comments = []domain.PostComment{{Content: "one"}} }).ID
				w.poll(p)
				return id
			},
		} {
			t.Run(name, func(t *testing.T) {
				w := newWorld(t)
				w.site.publish = saving(secretHandle, outWithoutID)
				id := send(w, w.healthy())
				comments, err := w.store.ListPostComments(w.ctx, id)
				if err != nil || len(comments) != 1 || comments[0].Status != domain.CommentFailed || len(w.site.comments) != 0 {
					t.Fatalf("comments %+v %v, sent %v", comments, err, w.site.comments)
				}
				if len(w.site.texts) != 1 || !strings.HasPrefix(w.site.texts[0], "⚠️ Đã đăng") || !strings.HasSuffix(w.site.texts[0], "Lỗi bình luận 1: chưa gửi vì Rotating không cho biết mã bài") {
					t.Fatalf("notice %q", w.site.texts)
				}
			})
		}
	})
}

// What the platform says about its limits while it is asked holds for the next publication.
func TestAPollStoresTheUsage(t *testing.T) {
	onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		w := newWorld(t)
		w.waiting(nil)
		w.site.publish = reply(domain.PublishResult{Pending: true, FinalRateLimit: domain.RateLimitUsage{CallCount: 91}}, nil)
		w.poll(w.healthy())
		if usage, err := w.queue.GetChannelRateLimit(w.ctx, w.page.RateLimitKey()); err != nil || usage.CallCount != 91 {
			t.Fatalf("usage %+v %v", usage, err)
		}
	})
}

// A platform that takes its time says at the last question what operators should know about the post.
func TestRemarkOfAPoll(t *testing.T) {
	onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		w := newWorld(t)
		w.waiting(nil)
		w.site.publish = reply(domain.PublishResult{ExternalPostID: "ext", Remark: "Rotating đang để bài ở chế độ Riêng tư"}, nil)
		w.poll(w.healthy())
		if len(w.site.texts) != 1 || !strings.HasPrefix(w.site.texts[0], "✅ Đã đăng") || !strings.Contains(w.site.texts[0], "\nRotating đang để bài ở chế độ Riêng tư") {
			t.Fatalf("notice %q", w.site.texts)
		}
	})
}

func refreshable(w *world) *domain.Channel {
	return w.connect("", cred{access: "access-0", refresh: "refresh-0", expires: at(time.Hour)})
}

// refreshDue is a channel whose token has to be refreshed now.
func refreshDue(w *world) *domain.Channel {
	return w.connect("", cred{access: "access-0", refresh: "refresh-0", expires: at(-time.Hour)})
}

// wrongKey makes the handle of every later process unreadable, and nothing else: the channel's token is sealed anew.
func wrongKey(w *world) {
	cipher, err := crypto.NewTokenCipher("another key")
	if err != nil {
		w.t.Fatal(err)
	}
	w.cipher = cipher
}

// T2, second table, and T7: what an answer makes of a waiting post.
func TestResultsOfAPoll(t *testing.T) {
	const day, failed, waits = 24 * time.Hour, domain.PostStatusFailed, domain.PostStatusAwaitingPlatform
	late := ends{status: failed, retries: 2, message: "outcome unknown: not confirmed within 24 hours", handle: true, notice: noticeUnknown}
	for name, tc := range map[string]struct {
		waited time.Duration
		page   func(w *world) *domain.Channel
		change func(w *world, id string)
		answer publishScript // nil: the platform must not be called
		want   ends
	}{
		"1 id":                   {answer: isOut, want: ends{status: domain.PostStatusPublished, retries: 1, notice: noticePublished}},
		"2 out without id":       {answer: outWithoutID, want: ends{status: domain.PostStatusPublished, retries: 1, handle: true, notice: noticePublished}},
		"3 forgotten":            {answer: forgotten, want: ends{status: failed, retries: 2, message: "outcome unknown: status: publication outcome unknown", unknown: true, notice: noticeUnknown}},
		"3 no handle":            {change: func(w *world, id string) { w.hold(id, "") }, want: ends{status: failed, retries: 2, message: "outcome unknown: the platform is working on the post, but nothing identifies the publication", unknown: true, notice: noticeUnknown}},
		"4 just asked":           {answer: stillWorking, want: ends{status: waits, retries: 1, handle: true, pollIn: 30 * time.Second}},
		"4 nearly ten minutes":   {waited: 10*time.Minute - 5*time.Second, answer: stillWorking, want: ends{status: waits, retries: 1, handle: true, pollIn: 30 * time.Second}},
		"4 ten minutes":          {waited: 10 * time.Minute, answer: stillWorking, want: ends{status: waits, retries: 1, handle: true, pollIn: 2 * time.Minute}},
		"4 nearly an hour":       {waited: time.Hour - 5*time.Second, answer: stillWorking, want: ends{status: waits, retries: 1, handle: true, pollIn: 2 * time.Minute}},
		"4 an hour":              {waited: time.Hour, answer: stillWorking, want: ends{status: waits, retries: 1, handle: true, pollIn: 10 * time.Minute}},
		"4 nearly a day":         {waited: day - 5*time.Second, answer: stillWorking, want: ends{status: waits, retries: 1, handle: true, pollIn: 10 * time.Minute}},
		"4 a day":                {waited: day, answer: stillWorking, want: late},
		"1 id after a day":       {waited: day, answer: isOut, want: ends{status: domain.PostStatusPublished, retries: 1, notice: noticePublished}},
		"5 dead, worth a retry":  {answer: died(refusal{code: 7, retryable: true}), want: ends{status: failed, retries: 2, retryIn: 5 * time.Minute, code: 7, message: "refused (7)"}},
		"5 dead for good":        {answer: died(refusal{code: 8}), want: ends{status: failed, retries: 2, code: 8, message: "refused (8)", notice: noticeFailed}},
		"6 network":              {answer: reset, want: ends{status: waits, retries: 1, handle: true, pollIn: 30 * time.Second}},
		"6 network after a day":  {waited: day, answer: reset, want: late},
		"6 refusal":              {answer: reply(domain.PublishResult{}, refusal{code: 9}), want: ends{status: waits, retries: 1, handle: true, pollIn: 30 * time.Second}},
		"6 limited":              {answer: reply(domain.PublishResult{}, limited{refusal{code: 4, retryable: true}, domain.Limit{Wait: 5 * time.Minute}}), want: ends{status: waits, retries: 1, handle: true, pollIn: 5 * time.Minute}},
		"6 token refused":        {answer: reply(domain.PublishResult{}, refusal{code: 190, token: true}), want: ends{status: waits, retries: 1, handle: true, notice: noticeLost, pollIn: 30 * time.Second}},
		"6 token renewed":        {page: refreshable, answer: reply(domain.PublishResult{}, refusal{code: 11, token: true}), want: ends{status: waits, retries: 1, handle: true, pollIn: 30 * time.Second}},
		"handle not saved again": {answer: saving(domain.PublishHandle{}, reset), want: ends{status: waits, retries: 1, handle: true, pollIn: 30 * time.Second}},
		"the platform hangs": {answer: func(ctx context.Context, _ domain.PublishRequest, _ func() string) (*domain.PublishResult, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}, want: ends{status: waits, retries: 1, handle: true, pollIn: 30 * time.Second}},
		"disconnected":             {change: disconnect, want: ends{status: waits, retries: 1, handle: true, pollIn: 30 * time.Second}},
		"disconnected for a day":   {waited: day, change: disconnect, want: late},
		"wrong key":                {change: func(w *world, _ string) { wrongKey(w) }, want: ends{status: waits, retries: 1, handle: true, pollIn: 30 * time.Second}},
		"wrong key, refresh due":   {page: refreshDue, change: func(w *world, _ string) { wrongKey(w) }, want: ends{status: waits, retries: 1, handle: true, pollIn: 30 * time.Second}},
		"wrong key for a day":      {waited: day, change: func(w *world, _ string) { wrongKey(w) }, want: late},
		"platform not configured":  {change: func(w *world, _ string) { w.site.desc.Platform = "OTHER" }, want: ends{status: waits, retries: 1, handle: true, pollIn: 30 * time.Second}},
		"the connection dies here": {page: expiring, want: ends{status: waits, retries: 1, handle: true, notice: noticeLost, pollIn: 30 * time.Second}},
	} {
		t.Run(name, func(t *testing.T) {
			onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
				w := newWorld(t)
				if tc.page != nil {
					w.page = tc.page(w)
				}
				post := w.waiting(nil)
				w.planned(post.ID, 1, nil)
				w.age(tc.waited)
				if tc.change != nil {
					tc.change(w, post.ID)
				}
				w.site.publish = tc.answer
				before := w.load(w.page.ID).TokenStatus
				p := w.healthy(func(l *worker.Limits) { l.PollCall = 50 * time.Millisecond })
				p.Poll(w.ctx, func() {})
				w.wantEnd(post.ID, tc.want)
				if tc.want == late && !strings.Contains(w.site.texts[len(w.site.texts)-1], "\nLý do: Rotating chưa xác nhận sau 24 giờ\n") {
					t.Fatalf("notice %q", w.site.texts)
				}
				if asked := len(w.site.requests); (tc.answer != nil) != (asked == 1) {
					t.Fatalf("the platform was asked %d times", asked)
				}
				if w.site.starts != 0 {
					t.Fatal("a poll started another publication")
				}
				if got := w.read(post.ID).PublishRun; (got == "run") != (tc.want.status == waits) {
					t.Fatalf("run id %q", got)
				}
				if after := w.load(w.page.ID).TokenStatus; strings.HasPrefix(name, "wrong key") && after != before {
					t.Fatalf("a wrong key made the channel %s", after)
				}
				logs, err := w.store.ListPublishLogsByPost(w.ctx, post.ID)
				if ended := tc.want.status != waits; err != nil || (len(logs) > 0) != (ended && tc.answer != nil) {
					t.Fatalf("%d steps logged, %v", len(logs), err)
				}
			})
		})
	}
}

func disconnect(w *world, _ string) {
	if err := w.store.UpdateChannelTokenStatus(w.ctx, w.page.ID, domain.TokenStatusExpired, time.Now()); err != nil {
		w.t.Fatal(err)
	}
}

// expiring is a channel whose token has to be refreshed now and cannot be.
func expiring(w *world) *domain.Channel {
	w.platform.answer = func(int) (*domain.TokenGrant, error) { return nil, domain.ErrRefreshRejected }
	return w.connect("", cred{access: "access-0", refresh: "refresh-0", expires: at(-time.Hour)})
}

// T7: a channel that is connected again within the day goes on where it was, after one alert.
func TestWaitingSurvivesAReconnect(t *testing.T) {
	onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		w := newWorld(t)
		w.page = expiring(w)
		post, p := w.waiting(nil), w.healthy()
		w.site.publish = isOut
		for range 3 {
			w.poll(p)
			w.age(time.Minute)
		}
		w.wantEnd(post.ID, ends{status: domain.PostStatusAwaitingPlatform, handle: true, notice: noticeLost, pollIn: -30 * time.Second})
		w.platform.answer = nil
		w.connect(w.page.ExternalID, cred{access: "new", refresh: "refresh-new", expires: at(time.Hour)})
		w.poll(p)
		w.wantEnd(post.ID, ends{status: domain.PostStatusPublished, notice: noticeLost + "|" + noticePublished})
	})
}

// T3: every way to run a post that has a handle passes it on, and never starts a second publication.
func TestTheHandleIsPassedOn(t *testing.T) {
	onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		for name, run := range map[string]func(w *world, p *process, id string){
			"retry": func(w *world, p *process, id string) {
				w.force(id, domain.PostStatusFailed, "run", false)
				past := time.Now().Add(-time.Minute)
				w.planned(id, 1, &past)
				w.tick(p)
			},
			"publish now": func(w *world, p *process, id string) {
				w.force(id, domain.PostStatusFailed, "run", false)
				_ = w.sendNow(p, id)
			},
			"recovery": func(w *world, p *process, id string) {
				w.force(id, domain.PostStatusProcessing, "run", false)
				w.age(6 * time.Minute)
				w.tick(p)
				if got := w.read(id); got.Status != domain.PostStatusFailed || got.NextRetryAt == nil || got.OutcomeUnknown || got.RetryCount != 1 || len(w.site.notices) != 0 {
					w.t.Fatalf("an interrupted upload is not continued: %s, notices %q", w.state(id), w.site.notices)
				}
				w.age(2 * time.Minute)
				w.tick(p)
			},
			"lost job": func(w *world, p *process, id string) {
				w.force(id, domain.PostStatusQueued, "run", false)
				w.age(11 * time.Minute)
				w.tick(p)
			},
			"poll": func(w *world, p *process, id string) { w.poll(p) },
		} {
			t.Run(name, func(t *testing.T) {
				w := newWorld(t)
				post := w.waiting(nil)
				w.site.publish = isOut
				run(w, w.healthy(), post.ID)
				if len(w.site.requests) != 1 || w.site.starts != 0 || w.site.requests[0].Handle["upload_url"] != secretHandle["upload_url"] {
					t.Fatalf("%d requests, %d starts", len(w.site.requests), w.site.starts)
				}
				if got := w.read(post.ID); got.Status != domain.PostStatusPublished || got.ExternalPostID != "ext" || got.HasPublishHandle() {
					t.Fatalf("%s", w.state(post.ID))
				}
			})
		}
	})
}

// Recovery without an attempt left, and of a post that has waited in the queue for too long: the platform still has the
// publication, so the posts are unconfirmed and keep the handle.
func TestAbandonedPostsWithAHandle(t *testing.T) {
	onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		for name, tc := range map[string]struct {
			status  string
			retries int
			unknown bool
			age     time.Duration
			want    ends
		}{
			"last attempt":   {domain.PostStatusProcessing, 2, false, 6 * time.Minute, ends{retries: 3, message: domain.RecoveredOpenMessage}},
			"unknown before": {domain.PostStatusProcessing, 0, true, 6 * time.Minute, ends{retries: 1, message: domain.RecoveredOpenMessage, unknown: true}},
			"too late":       {domain.PostStatusQueued, 1, false, 25 * time.Hour, ends{retries: 1, message: domain.RecoveredLateUnknownMessage}},
		} {
			t.Run(name, func(t *testing.T) {
				w := newWorld(t)
				post := w.waiting(nil)
				w.planned(post.ID, tc.retries, nil)
				w.force(post.ID, tc.status, "run", tc.unknown)
				w.age(tc.age)
				w.tick(w.healthy())
				tc.want.status, tc.want.handle, tc.want.notice = domain.PostStatusFailed, true, noticeUnknown
				w.wantEnd(post.ID, tc.want)
				reason := "PostPilot bị ngắt giữa lúc đăng"
				if name == "too late" {
					reason = "kẹt hơn 24 giờ sau lần đăng trước"
				}
				if want := "⚠️ Chưa rõ đã đăng hay chưa · Shop A\nLý do: " + reason + "\nKiểm tra Account trước khi đăng lại"; w.site.texts[0] != want {
					t.Fatalf("notice %q", w.site.texts[0])
				}
				if !w.read(post.ID).Unconfirmed() || len(w.site.requests) != 0 {
					t.Fatalf("%s after %d requests", w.state(post.ID), len(w.site.requests))
				}
			})
		}
	})
}

// Two workers poll at the same time: every question is asked by one of them, and a dead one loses its claim.
func TestTwoPollers(t *testing.T) {
	onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		w := newWorld(t)
		const posts = 12
		var ids []string
		for range posts {
			ids = append(ids, w.waiting(nil).ID)
		}
		w.site.publish = isOut
		var wg sync.WaitGroup
		for range 2 {
			p := w.healthy()
			wg.Go(func() { w.poll(p) })
		}
		wg.Wait()
		if len(w.site.requests) != posts || len(w.site.notices) != posts {
			t.Fatalf("%d questions and %d notices for %d posts", len(w.site.requests), len(w.site.notices), posts)
		}
		for _, id := range ids {
			if got := w.read(id); got.Status != domain.PostStatusPublished {
				t.Fatal(w.state(id))
			}
		}

		post := w.waiting(nil)
		if a, err := w.store.ClaimPoll(w.ctx, 2*time.Minute); err != nil || a == nil || a.Post.ID != post.ID || a.Post.PublishRun != "run" || a.Waited > 5*time.Second {
			t.Fatalf("claimed %+v %v", a, err)
		}
		if a, err := w.store.ClaimPoll(w.ctx, 2*time.Minute); err != nil || a != nil {
			t.Fatalf("claimed twice: %+v %v", a, err)
		}
		w.age(121 * time.Second)
		if a, err := w.store.ClaimPoll(w.ctx, 2*time.Minute); err != nil || a == nil || a.Waited < 2*time.Minute || a.Waited > 130*time.Second {
			t.Fatalf("a lapsed claim: %+v %v", a, err)
		}
		foreign, _ := w.workspace()
		w.age(time.Hour)
		if a, err := w.store.ClaimPoll(foreign, time.Minute); err != nil || a != nil {
			t.Fatalf("claimed by another workspace: %+v %v", a, err)
		}
		if _, err := w.store.ClaimPoll(t.Context(), time.Minute); err == nil {
			t.Fatal("claimed without a workspace")
		}
	})
}

// While one poller claims a post, another one neither waits for it nor claims it again.
func TestPostgresPollersSkipAClaimInProgress(t *testing.T) {
	onPostgres(t, func(t *testing.T, e *credEnv) {
		page := e.page()
		var posts []*domain.Post
		for range 2 {
			p := e.duePost(page, nil)
			e.force(p.ID, domain.PostStatusAwaitingPlatform, "run", false)
			posts = append(posts, p)
			e.age(time.Second)
		}
		tx, err := e.postgres.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(t.Context(), "UPDATE posts SET next_poll_at = NOW() + INTERVAL '2 minutes' WHERE id = $1", posts[0].ID); err != nil {
			t.Fatal(err)
		}
		started := time.Now()
		if a, err := e.store.ClaimPoll(e.ctx, time.Minute); err != nil || a == nil || a.Post.ID != posts[1].ID {
			t.Fatalf("claimed %+v %v, want the post nobody works on", a, err)
		}
		if a, err := e.store.ClaimPoll(e.ctx, time.Minute); err != nil || a != nil || time.Since(started) > 2*time.Second {
			t.Fatalf("claimed %+v %v after %s", a, err, time.Since(started))
		}
	})
}

// The post that has been due longest is asked about first.
func TestPollsAreAskedInTurn(t *testing.T) {
	onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		w := newWorld(t)
		var want []string
		for range 3 {
			want = append(want, w.waiting(nil).ID)
			w.age(time.Second)
		}
		w.site.publish = stillWorking
		w.poll(w.healthy())
		var got []string
		for _, r := range w.site.requests {
			got = append(got, r.Post.ID)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("asked about %v, want %v", got, want)
		}
	})
}

// slowly answers like script, but takes its time.
func slowly(d time.Duration, script publishScript) publishScript {
	return func(ctx context.Context, req domain.PublishRequest, accept func() string) (*domain.PublishResult, error) {
		time.Sleep(d)
		return script(ctx, req, accept)
	}
}

// A turn is short: a workspace that has used it up waits behind the others.
func TestATurnOfPollsEnds(t *testing.T) {
	onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		for name, tc := range map[string]struct {
			answer publishScript
			change func(*worker.Limits)
			asked  int
			asides int
			more   bool
		}{
			"after a published post":       {isOut, func(*worker.Limits) {}, 1, 1, true},
			"after enough questions":       {stillWorking, func(l *worker.Limits) { l.PollPosts = 2 }, 2, 0, true},
			"after its time":               {slowly(60*time.Millisecond, stillWorking), func(l *worker.Limits) { l.PollTurn = 50 * time.Millisecond }, 1, 0, true},
			"when nothing more is due":     {stillWorking, func(*worker.Limits) {}, 3, 0, false},
			"a failed post does not count": {died(refusal{code: 8}), func(*worker.Limits) {}, 3, 0, false},
		} {
			t.Run(name, func(t *testing.T) {
				w := newWorld(t)
				for range 3 {
					w.waiting(nil)
				}
				w.site.publish = tc.answer
				asides := 0
				more := w.healthy(tc.change).Poll(w.ctx, func() { asides++ })
				if len(w.site.requests) != tc.asked || asides != tc.asides || more != tc.more {
					t.Fatalf("%d questions, %d times aside, more %v", len(w.site.requests), asides, more)
				}
			})
		}
	})
}

// T14: a workspace with many waiting posts and slow comments does not hold up another one.
func TestPollingIsFair(t *testing.T) {
	onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		w := newWorld(t)
		busy := make([]*domain.Post, 500)
		for i := range busy {
			busy[i] = w.waiting(func(p *domain.Post) { p.Comments = []domain.PostComment{{Content: fmt.Sprint(i)}} })
		}
		other := &world{credEnv: &credEnv{}, site: w.site, queue: w.queue}
		*other.credEnv = *w.credEnv
		other.ctx, other.org = w.workspace()
		other.page = other.connect("", cred{access: "a"})
		quick, dead := other.waiting(nil), other.waiting(nil)
		w.site.publish = func(ctx context.Context, req domain.PublishRequest, accept func() string) (*domain.PublishResult, error) {
			if req.Post.ID == dead.ID {
				return died(refusal{code: 8})(ctx, req, accept)
			}
			return isOut(ctx, req, accept)
		}
		p := w.healthy(func(l *worker.Limits) {
			l.PollPlaces, l.CommentDelays, l.Stop = 1, []time.Duration{time.Hour}, 50*time.Millisecond
		})
		p.store.orgs = []string{w.org, other.org}
		p.PollTick(w.ctx) // one tick for everything
		for deadline := time.Now().Add(20 * time.Second); other.read(quick.ID).Status != domain.PostStatusPublished || other.read(dead.ID).Status != domain.PostStatusFailed; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("busy %s\nquick %s\ndead %s", w.state(busy[0].ID), other.state(quick.ID), other.state(dead.ID))
			}
		}
		if got := w.read(busy[0].ID).Status; got != domain.PostStatusPublished {
			t.Fatalf("set-up: the busy workspace was not first: %s", got)
		}
		p.Stop()
	})
}

// T10: a platform that repeats the handle everywhere. It must not leave the process.
func TestTheHandleStaysSecret(t *testing.T) {
	leak := func(req domain.PublishRequest) string {
		h := secretHandle
		return strings.Join([]string{h["publish_id"], h["upload_url"], url.QueryEscape(h["upload_url"]), url.PathEscape(h["upload_url"]),
			strings.ToLower(url.QueryEscape(h["upload_url"])), html.EscapeString(h["upload_url"]),
			`{"u":"https://up.test/v?key=a\u0026b=c d"}`, `{"u":"https:\/\/up.test\/v?key=a&b=c d"}`,
			"GET /sessions/session-5-long?token=token-6-long: 404", `{"token":"token-6-long"}`, "no session session-5-long",
			"bad sig QUJD+token-7/x==", "bad sig QUJD token-7/x==", "no part a/session-8-long", "no part a%2Fsession-8-long"}, " ")
	}
	leaking := func(result domain.PublishResult, wrap func(error) error) publishScript {
		return func(_ context.Context, req domain.PublishRequest, _ func() string) (*domain.PublishResult, error) {
			if len(req.Handle) == 0 {
				if err := req.SaveHandle(secretHandle); err != nil {
					return nil, err
				}
			}
			err := wrap(&url.Error{Op: "Put", URL: secretHandle["upload_url"], Err: errors.New(leak(req))})
			r := result
			r.Remark = leak(req)
			r.Steps = []domain.PublishStepOutcome{{Action: "ASK " + secretHandle["publish_id"], Stage: leak(req), RequestSummary: leak(req), RawResponse: leak(req), Error: err}}
			return &r, err
		}
	}
	plainly := func(err error) error { return err }
	asRefusal := func(err error) error { return leakyRefusal{refusal{code: 9}, err} }
	inWords := func(err error) error { return wordyRefusal{leakyRefusal{refusal{code: 9}, err}} }
	doubted := func(as func(error) error) func(error) error {
		return func(err error) error { return fmt.Errorf("%w: %w", domain.ErrOutcomeUnknown, as(err)) }
	}
	onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		for name, script := range map[string]publishScript{
			"network error":     leaking(domain.PublishResult{}, plainly),
			"refusal":           leaking(domain.PublishResult{}, asRefusal),
			"dead":              leaking(domain.PublishResult{Dead: true}, asRefusal),
			"unknown":           leaking(domain.PublishResult{}, doubted(plainly)),
			"refusal, in words": leaking(domain.PublishResult{}, inWords),
			"dead, in words":    leaking(domain.PublishResult{Dead: true}, inWords),
			"unknown, in words": leaking(domain.PublishResult{}, doubted(inWords)),
			"out":               leaking(domain.PublishResult{ExternalPostID: "out-1"}, plainly),
		} {
			for _, origin := range []string{"run", "last run", "poll", "late poll"} {
				t.Run(name+"/"+origin, func(t *testing.T) {
					w := newWorld(t)
					w.site.publish = script
					p := w.healthy()
					var answer error
					var id string
					switch origin {
					case "poll", "late poll":
						id = w.waiting(nil).ID
						if origin == "late poll" {
							w.age(25 * time.Hour)
						}
						w.poll(p)
					default:
						id = w.duePost(w.page, nil).ID
						if origin == "last run" {
							w.planned(id, 2, nil)
						}
						answer = w.sendNow(p, id)
					}
					logs, err := w.store.ListPublishLogsByPost(w.ctx, id)
					if err != nil {
						t.Fatal(err)
					}
					post := w.read(id)
					var seen strings.Builder
					fmt.Fprintf(&seen, "%v\n%v\n%s\n%s\n", answer, w.site.texts, post.LastErrorMessage, w.logs.String())
					for _, l := range logs {
						fmt.Fprintf(&seen, "%s %s %s\n", l.Action, l.RequestSummary, l.ResponseBody)
					}
					raw, err := post.MarshalJSON()
					if err != nil {
						t.Fatal(err)
					}
					seen.Write(raw)
					if post.HasPublishHandle() && strings.Contains(string(raw), post.EncryptedPublishHandle) {
						t.Fatal("a response carries the sealed handle")
					}
					for _, secret := range []string{"secret-1", "up.test", "key=a", "key%3Da", "key%3da", "session-5", "token-6", "token-7", "session-8"} {
						if strings.Contains(seen.String(), secret) {
							t.Fatalf("%q got out:\n%s", secret, seen.String())
						}
					}
					if strings.HasSuffix(origin, "run") && !strings.Contains(seen.String(), "[redacted]") {
						t.Fatalf("set-up: nothing was replaced\n%s", seen.String())
					}
				})
			}
		}
	})
}

// leakyRefusal is a refusal of the platform whose texts repeat the request.
type leakyRefusal struct {
	refusal
	cause error
}

func (e leakyRefusal) Error() string  { return "refused: " + e.cause.Error() }
func (e leakyRefusal) Reason() string { return e.cause.Error() }

// wordyRefusal repeats it in the words for operators, too.
type wordyRefusal struct{ leakyRefusal }

func (e wordyRefusal) OperatorText() string { return "bị từ chối: " + e.cause.Error() }

// SaveHandle tells the adapter nothing about why it failed.
func TestSaveHandleAnswersWithAFixedError(t *testing.T) {
	onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		w := newWorld(t)
		post := w.duePost(w.page, nil)
		var got error
		w.site.publish = func(_ context.Context, req domain.PublishRequest, _ func() string) (*domain.PublishResult, error) {
			got = req.SaveHandle(secretHandle)
			return nil, fmt.Errorf("upload to %s: %w", secretHandle["upload_url"], got)
		}
		answer := w.sendNow(w.process(fault{kind: failUnwritten, name: "SavePublishHandle"}), post.ID)
		if got == nil || got.Error() != "the publication could not be recorded" || answer.Error() != "upload to [redacted]: the publication could not be recorded" {
			t.Fatalf("SaveHandle %v, run %v", got, answer)
		}
		w.wantEnd(post.ID, ends{status: domain.PostStatusFailed, retries: 1, message: "outcome unknown: upload to [redacted]: the publication could not be recorded", unknown: true, notice: noticeUnknown})
	})
}

// T11: a sealed handle opens only on its own post, in its own workspace.
func TestSealedHandlesAreBoundToTheirPost(t *testing.T) {
	store := database.NewInMemoryStore()
	e := newCredEnv(t, nil, func() database.Store { return store })
	svc := e.service(e.store)
	page := e.page()
	mine, other := e.duePost(page, nil), e.duePost(page, nil)
	sealed, err := svc.SealHandle(e.ctx, mine, secretHandle)
	if err != nil {
		t.Fatal(err)
	}
	open := func(ctx context.Context, post domain.Post, value string) (domain.PublishHandle, error) {
		post.EncryptedPublishHandle = value
		return svc.OpenHandle(ctx, &post)
	}
	if got, err := open(e.ctx, *mine, sealed); err != nil || !maps.Equal(got, secretHandle) {
		t.Fatalf("%v %v", got, err)
	}
	foreign, foreignOrg := e.workspace()
	moved := *mine
	moved.OrganizationID = foreignOrg
	for name, try := range map[string]func() (domain.PublishHandle, error){
		"on another post":      func() (domain.PublishHandle, error) { return open(e.ctx, *other, sealed) },
		"by another workspace": func() (domain.PublishHandle, error) { return open(foreign, *mine, sealed) },
		"in another workspace": func() (domain.PublishHandle, error) { return open(foreign, moved, sealed) },
		"without a workspace":  func() (domain.PublishHandle, error) { return open(t.Context(), *mine, sealed) },
		"as an access token": func() (domain.PublishHandle, error) {
			v, _ := e.cipher.Encrypt(`{"a":"b"}`)
			return open(e.ctx, *mine, v)
		},
		"damaged": func() (domain.PublishHandle, error) { return open(e.ctx, *mine, sealed[:len(sealed)-4]+"AAAA") },
		"sealed for someone else": func() (domain.PublishHandle, error) {
			v, err := svc.SealHandle(foreign, mine, secretHandle)
			return domain.PublishHandle{"v": v}, err
		},
		"empty": func() (domain.PublishHandle, error) {
			v, err := svc.SealHandle(e.ctx, mine, nil)
			return domain.PublishHandle{"v": v}, err
		},
	} {
		if got, err := try(); err == nil {
			t.Errorf("%s: %v", name, got)
		} else if strings.Contains(err.Error(), "secret-1") {
			t.Errorf("%s: the error repeats the handle: %v", name, err)
		}
	}
	if got, err := open(e.ctx, *mine, ""); err != nil || got != nil {
		t.Fatalf("a post without a handle: %v %v", got, err)
	}
}

// The adapter gets a copy: it cannot change what PostPilot has stored.
func TestTheAdapterGetsACopyOfTheHandle(t *testing.T) {
	onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		w := newWorld(t)
		post := w.waiting(nil)
		w.site.publish = func(ctx context.Context, req domain.PublishRequest, accept func() string) (*domain.PublishResult, error) {
			clear(req.Handle)
			return stillWorking(ctx, req, accept)
		}
		w.poll(w.healthy())
		w.wantEnd(post.ID, ends{status: domain.PostStatusAwaitingPlatform, handle: true, pollIn: 30 * time.Second})
	})
}
