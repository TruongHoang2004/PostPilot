package database_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/infra/redis"
	"github.com/TruongHoang2004/PostPilot/internal/worker"
)

const (
	noticePublished = "✅ Đã đăng"
	noticeFailed    = "❌ Đăng lỗi"
	noticeUnknown   = "⚠️ Chưa rõ đã đăng hay chưa"
)

// refusal is an answer of the platform.
type refusal struct {
	code      int
	retryable bool
	token     bool // the access token is refused
}

func (e refusal) Error() string        { return fmt.Sprintf("refused (%d)", e.code) }
func (e refusal) ErrorCode() int       { return e.code }
func (refusal) Subcode() int           { return 0 }
func (refusal) IsRateLimited() bool    { return false }
func (e refusal) IsTokenInvalid() bool { return e.token }
func (e refusal) IsRetryable() bool    { return e.retryable }

func stepWith(id string, err error) (*domain.PublishResult, error) {
	return &domain.PublishResult{ExternalPostID: id, Steps: []domain.PublishStepOutcome{{Action: "PUBLISH", Error: err}}}, err
}

func (w *world) healthy(change ...func(*worker.Limits)) *process {
	return w.process(fault{at: -1}, change...)
}

// queued lets a worker find the due post and push its job.
func (w *world) queued(p *process) domain.PublishJobPayload {
	w.t.Helper()
	if n := p.sched.ScanAndEnqueueDuePosts(w.ctx); n != 1 {
		w.t.Fatalf("%d posts were due", n)
	}
	job, err := w.queue.DequeuePublishJob(w.ctx, domain.QueueTierFast, 0)
	if err != nil {
		w.t.Fatal(err)
	}
	return *job
}

func (w *world) wantRest(id string, want resting, notices ...string) *domain.Post {
	w.t.Helper()
	post := w.read(id)
	if got := (resting{post.Status, post.OutcomeUnknown, len(w.site.public)}); got != want || post.NextRetryAt != nil {
		w.t.Fatalf("the post is %+v, want %+v\n%s", got, want, w.state(id))
	}
	if !slices.Equal(w.site.notices, notices) {
		w.t.Fatalf("notices %q, want %q", w.site.notices, notices)
	}
	return post
}

// frozen is a run whose request the platform answers only when the test says so.
type frozen struct {
	sending chan struct{} // closed when the request has arrived
	answer  chan struct{} // close it to answer
	ended   chan struct{} // closed when the run has ended
	by      *process
}

func (w *world) freeze(p *process, job domain.PublishJobPayload, reply func(accept func() string) (*domain.PublishResult, error)) *frozen {
	f := &frozen{make(chan struct{}), make(chan struct{}), make(chan struct{}), p}
	var first sync.Once
	w.site.publish = func(_ context.Context, _ domain.PublishRequest, accept func() string) (*domain.PublishResult, error) {
		held := false
		first.Do(func() { held = true })
		if !held {
			return stepWith(accept(), nil)
		}
		close(f.sending)
		<-f.answer
		return reply(accept)
	}
	go func() { defer close(f.ended); _ = p.ProcessJob(w.ctx, job) }()
	<-f.sending
	return f
}

func accepted(accept func() string) (*domain.PublishResult, error) { return stepWith(accept(), nil) }

func TestDuplicateJobs(t *testing.T) {
	onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		t.Run("after an unclear end the post is not sent again", func(t *testing.T) { // case C
			w := newWorld(t)
			post, p := w.duePost(w.page, nil), w.healthy()
			w.site.publish = func(_ context.Context, _ domain.PublishRequest, accept func() string) (*domain.PublishResult, error) {
				accept()
				return stepWith("", errors.New("connection reset"))
			}
			job := w.queued(p)
			for range 3 {
				_ = p.ProcessJob(w.ctx, job)
			}
			w.settle(post.ID)
			got := w.wantRest(post.ID, unknownSent, noticeUnknown)
			if w.site.starts != 1 || got.LastErrorMessage != "outcome unknown: connection reset" || got.RetryCount != 1 {
				t.Fatalf("%d starts, %s", w.site.starts, w.state(post.ID))
			}
			if want := "⚠️ Chưa rõ đã đăng hay chưa · Shop A\nLý do: Rotating không trả lời rõ ràng\nKiểm tra Account trước khi đăng lại"; w.site.texts[0] != want {
				t.Fatalf("notice %q", w.site.texts[0])
			}
		})
		t.Run("the other job ends between read and start", func(t *testing.T) {
			w := newWorld(t)
			post, a, b := w.duePost(w.page, nil), w.healthy(), w.healthy()
			job := w.queued(a)
			a.first = map[string]func(){"StartPost": func() { _ = b.ProcessJob(w.ctx, job) }}
			if err := a.ProcessJob(w.ctx, job); err != nil {
				t.Fatal(err)
			}
			w.wantRest(post.ID, sentOnce, noticePublished)
		})
		t.Run("while the first is sending, over the limit", func(t *testing.T) { // case D
			w := newWorld(t)
			post, a, b := w.duePost(w.page, nil), w.healthy(), w.healthy()
			job := w.queued(a)
			run := w.freeze(a, job, accepted)
			before := w.state(post.ID)
			if err := w.queue.SaveChannelRateLimit(w.ctx, w.page.ExternalID, domain.RateLimitUsage{CallCount: 95}); err != nil {
				t.Fatal(err)
			}
			if err := b.ProcessJob(w.ctx, job); err != nil || w.state(post.ID) != before {
				t.Fatalf("%v, the running post became %s", err, w.state(post.ID))
			}
			close(run.answer)
			<-run.ended
			w.wantRest(post.ID, sentOnce, noticePublished)
		})
		t.Run("the post waits for approval again", func(t *testing.T) { // case E
			w := newWorld(t)
			post, p := w.duePost(w.page, nil), w.healthy()
			if err := w.queue.SaveChannelRateLimit(w.ctx, w.page.ExternalID, domain.RateLimitUsage{CallCount: 95}); err != nil {
				t.Fatal(err)
			}
			job := w.queued(p)
			_ = p.ProcessJob(w.ctx, job)
			text := "nobody has read this"
			edited, err := w.store.UpdatePost(w.ctx, post.ID, domain.PostPatch{Content: &text, RequireReview: true})
			if err != nil || edited.Status != domain.PostStatusPendingApproval {
				t.Fatalf("%+v %v", edited, err)
			}
			before := w.state(post.ID)
			if err := p.ProcessJob(w.ctx, job); err != nil || w.state(post.ID) != before {
				t.Fatalf("%v, the post became %s", err, w.state(post.ID))
			}
			if err := w.queue.DeleteChannelRateLimit(w.ctx, w.page.ExternalID); err != nil {
				t.Fatal(err)
			}
			for range 3 {
				w.age(16 * time.Minute)
				w.tick(p)
			}
			if w.site.starts != 0 || w.read(post.ID).Status != domain.PostStatusPendingApproval {
				t.Fatalf("unreviewed content was sent %d times: %s", w.site.starts, w.state(post.ID))
			}
		})
		t.Run("recovery pushes a job that is still waiting", func(t *testing.T) {
			w := newWorld(t)
			post, p := w.duePost(w.page, nil), w.healthy()
			p.sched.ScanAndEnqueueDuePosts(w.ctx)
			run := w.read(post.ID).PublishRun
			w.age(11 * time.Minute)
			if err := p.RecoverAll(w.ctx); err != nil || w.jobs() != 2 || w.read(post.ID).PublishRun != run {
				t.Fatalf("%v, %d jobs, %s", err, w.jobs(), w.state(post.ID))
			}
			w.drain(p)
			w.wantRest(post.ID, sentOnce, noticePublished)
		})
	})
}

// Case F: during an outage of the database the workers take every job and cannot read the post.
func TestJobsLostInAnOutageAreSentLater(t *testing.T) {
	onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		w := newWorld(t)
		post := w.duePost(w.page, nil)
		p := w.process(fault{kind: failUnwritten, name: "GetPostByID"})
		w.tick(p)
		if w.jobs() != 0 || w.read(post.ID).Status != domain.PostStatusQueued {
			t.Fatalf("set-up: %d jobs, %s", w.jobs(), w.state(post.ID))
		}
		w.settle(post.ID)
		w.wantRest(post.ID, sentOnce, noticePublished)
	})
}

// The answer of a run that lost its post: a publication always counts, a failure does not.
func TestLateAnswers(t *testing.T) {
	refused := func(func() string) (*domain.PublishResult, error) { return stepWith("", refusal{code: 9}) }
	onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		arrange := func(t *testing.T, reply func(func() string) (*domain.PublishResult, error)) (*world, *domain.Post, *process, *frozen) {
			w := newWorld(t)
			post := w.duePost(w.page, func(p *domain.Post) { p.Comments = []domain.PostComment{{Content: "one"}} })
			a, b := w.healthy(), w.healthy()
			run := w.freeze(a, w.queued(a), reply)
			w.age(6 * time.Minute)
			if err := b.RecoverAll(w.ctx); err != nil {
				t.Fatal(err)
			}
			got := w.wantRest(post.ID, unknownNone, noticeUnknown)
			if got.LastErrorMessage != domain.RecoveredCutMessage || !strings.Contains(w.site.texts[0], "Lý do: PostPilot bị ngắt giữa lúc đăng") {
				t.Fatalf("%s, notice %q", w.state(post.ID), w.site.texts[0])
			}
			return w, post, b, run
		}
		wantHeldComments := func(t *testing.T, w *world, id string) {
			t.Helper()
			comments, err := w.store.ListPostComments(w.ctx, id)
			if err != nil || len(comments) != 1 || comments[0].Status != domain.CommentFailed || w.site.comments["one"] != 0 {
				t.Fatalf("comments %+v %v, sent %v", comments, err, w.site.comments)
			}
			if last := w.site.texts[len(w.site.texts)-1]; !strings.Contains(last, "Bình luận: 0/1\nLỗi bình luận 1: chưa gửi vì bài bị thay đổi trong lúc đăng") {
				t.Fatalf("notice %q", last)
			}
		}
		t.Run("published after recovery", func(t *testing.T) {
			w, post, _, run := arrange(t, accepted)
			close(run.answer)
			<-run.ended
			w.wantRest(post.ID, sentOnce, noticeUnknown, "⚠️ Đã đăng")
			wantHeldComments(t, w, post.ID)
		})
		t.Run("refused after recovery", func(t *testing.T) {
			w, post, _, run := arrange(t, refused)
			before := w.state(post.ID)
			close(run.answer)
			<-run.ended
			w.wantRest(post.ID, unknownNone, noticeUnknown)
			if got := w.state(post.ID); got != before {
				t.Fatalf("a late failure changed the post\n got %s\nwant %s", got, before)
			}
		})
		t.Run("published after a cancel", func(t *testing.T) {
			w, post, _, run := arrange(t, accepted)
			if err := w.store.CancelPost(w.ctx, post.ID); err != nil {
				t.Fatal(err)
			}
			close(run.answer)
			<-run.ended
			w.wantRest(post.ID, sentOnce, noticeUnknown, "⚠️ Đã đăng")
			wantHeldComments(t, w, post.ID)
		})
		t.Run("published after a cancel, and the answer of the store is lost", func(t *testing.T) {
			w, post, _, run := arrange(t, accepted)
			if err := w.store.CancelPost(w.ctx, post.ID); err != nil {
				t.Fatal(err)
			}
			at := len(run.by.log()) + 1 // after the log of the request
			run.by.mu.Lock()
			run.by.fault = fault{kind: writeThenFail, at: at}
			run.by.mu.Unlock()
			close(run.answer)
			<-run.ended
			if calls := run.by.log(); calls[at] != "MarkPostPublished" || calls[at+1] != "MarkPostPublished" {
				t.Fatalf("set-up: %q", calls)
			}
			w.wantRest(post.ID, sentOnce, noticeUnknown, "⚠️ Đã đăng")
			wantHeldComments(t, w, post.ID)
		})
		t.Run("published during a resend", func(t *testing.T) {
			w, post, b, run := arrange(t, accepted)
			failed := w.read(post.ID)
			queued, err := w.store.QueuePost(w.ctx, post.ID, failed.PublishRun, time.Now().UTC())
			if err != nil {
				t.Fatal(err)
			}
			b.first = map[string]func(){"MarkPostPublished": func() { close(run.answer); <-run.ended }}
			if err := b.ProcessJob(w.ctx, queued.Job(time.Now())); err != nil {
				t.Fatal(err)
			}
			got := w.wantRest(post.ID, resting{domain.PostStatusPublished, false, 2}, noticeUnknown, "⚠️ Đã đăng")
			if got.ExternalPostID != "ext-2" || !strings.Contains(w.logs.String(), "The post is on the platform twice") {
				t.Fatalf("%s, log %s", w.state(post.ID), w.logs.String())
			}
		})
	})
}

// A person sends an unconfirmed post again. Until that run publishes it, the post stays unconfirmed and is never planned.
func TestResendOfAnUnconfirmedPost(t *testing.T) {
	onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		for name, tc := range map[string]struct {
			answer    error
			throttled bool
			notice    string
		}{
			"refused":           {answer: refusal{code: 9}, notice: noticeFailed},
			"refused for now":   {answer: refusal{code: 2, retryable: true}, notice: noticeFailed},
			"unclear again":     {answer: errors.New("connection reset"), notice: noticeUnknown},
			"over the limit":    {throttled: true, notice: noticeFailed},
			"published at last": {notice: noticePublished},
		} {
			t.Run(name, func(t *testing.T) {
				w := newWorld(t)
				post, p := w.duePost(w.page, nil), w.healthy()
				w.force(post.ID, domain.PostStatusFailed, "old", true)
				w.site.publish = func(_ context.Context, _ domain.PublishRequest, accept func() string) (*domain.PublishResult, error) {
					if tc.answer != nil {
						return stepWith("", tc.answer)
					}
					return stepWith(accept(), nil)
				}
				if tc.throttled {
					if err := w.queue.SaveChannelRateLimit(w.ctx, w.page.ExternalID, domain.RateLimitUsage{CallCount: 95}); err != nil {
						t.Fatal(err)
					}
				}
				queued, err := w.store.QueuePost(w.ctx, post.ID, "old", time.Now().UTC())
				if err != nil {
					t.Fatal(err)
				}
				if err := p.PublishDirect(w.ctx, queued); (err == nil) != (tc.notice == noticePublished) {
					t.Fatalf("answer %v", err)
				}
				want := unknownNone
				if tc.notice == noticePublished {
					want = sentOnce
				}
				w.wantRest(post.ID, want, tc.notice)
				w.settle(post.ID)
				w.wantRest(post.ID, want, tc.notice)
			})
		}
	})
}

func TestSignOfLife(t *testing.T) {
	onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		quick := func(l *worker.Limits) { l.Renew = 10 * time.Millisecond }
		t.Run("a run that renews is left alone", func(t *testing.T) {
			w := newWorld(t)
			post, a, b := w.duePost(w.page, nil), w.healthy(quick), w.healthy()
			run := w.freeze(a, w.queued(a), accepted)
			for range 3 {
				w.age(4 * time.Minute)
				time.Sleep(60 * time.Millisecond)
				if err := b.RecoverAll(w.ctx); err != nil {
					t.Fatal(err)
				}
			}
			close(run.answer)
			<-run.ended
			w.wantRest(post.ID, sentOnce, noticePublished)
		})
		for name, store := range map[string]fault{
			"renewals fail": {kind: failUnwritten, name: "RenewRun"},
			"renewals hang": {at: -1},
		} {
			t.Run(name, func(t *testing.T) {
				w := newWorld(t)
				post := w.duePost(w.page, nil)
				a := w.process(store, quick, func(l *worker.Limits) { l.GiveUp = 80 * time.Millisecond })
				if name == "renewals hang" {
					a.first = map[string]func(){"RenewRun": func() { <-w.over }}
				}
				w.site.publish = func(ctx context.Context, _ domain.PublishRequest, _ func() string) (*domain.PublishResult, error) {
					select {
					case <-ctx.Done():
						return stepWith("", ctx.Err())
					case <-time.After(5 * time.Second):
						return stepWith("", errors.New("the run was not cut"))
					}
				}
				_ = a.ProcessJob(w.ctx, w.queued(a))
				if got := w.wantRest(post.ID, unknownNone, noticeUnknown); got.LastErrorMessage != "outcome unknown: context canceled" {
					t.Fatalf("%s", w.state(post.ID))
				}
			})
		}
		t.Run("a run that lost its post is cut and ends silently", func(t *testing.T) {
			w := newWorld(t)
			post, a := w.duePost(w.page, nil), w.healthy(quick)
			w.site.publish = func(ctx context.Context, _ domain.PublishRequest, _ func() string) (*domain.PublishResult, error) {
				w.force(post.ID, domain.PostStatusFailed, "someone else", true)
				<-ctx.Done()
				return stepWith("", ctx.Err())
			}
			_ = a.ProcessJob(w.ctx, w.queued(a))
			w.wantRest(post.ID, unknownNone)
			if got := w.read(post.ID); got.PublishRun != "someone else" {
				t.Fatalf("%s", w.state(post.ID))
			}
		})
		t.Run("comments may take longer than a renewal", func(t *testing.T) {
			w := newWorld(t)
			post := w.duePost(w.page, func(p *domain.Post) { p.Comments = []domain.PostComment{{Content: "one"}, {Content: "two"}} })
			a := w.healthy(quick, func(l *worker.Limits) {
				l.GiveUp, l.CommentDelays = 60*time.Millisecond, []time.Duration{100 * time.Millisecond}
			})
			if err := a.ProcessJob(w.ctx, w.queued(a)); err != nil {
				t.Fatal(err)
			}
			w.wantRest(post.ID, sentOnce, noticePublished)
			if w.site.comments["one"] != 1 || w.site.comments["two"] != 1 {
				t.Fatalf("comments %v", w.site.comments)
			}
		})
	})
}

func TestRecoveryTellsTheOperators(t *testing.T) {
	onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		w := newWorld(t)
		post, p := w.duePost(w.page, nil), w.healthy()
		w.force(post.ID, domain.PostStatusQueued, "run", false)
		w.age(25 * time.Hour)
		w.tick(p)
		w.wantRest(post.ID, resting{domain.PostStatusFailed, false, 0}, noticeFailed)
		if want := "❌ Đăng lỗi · Shop A\nKhâu: Hàng đợi\nLý do: kẹt hơn 24 giờ, chưa gửi lên Rotating"; w.site.texts[0] != want {
			t.Fatalf("notice %q", w.site.texts[0])
		}
		text := "again"
		if _, err := w.store.UpdatePost(w.ctx, post.ID, domain.PostPatch{Content: &text}); err != nil {
			t.Fatalf("nothing was sent, so the post can be edited: %v", err)
		}
	})
}

// Shutdown: the signal ends the loops; a run gets time to finish, then it is cut and still stores how it ended.
func TestStop(t *testing.T) {
	onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		start := func(w *world, change func(*worker.Limits), first ...map[string]func()) (*process, context.CancelFunc) {
			p := w.healthy(change)
			for _, arrange := range first {
				p.first = arrange
			}
			p.sched.ScanAndEnqueueDuePosts(w.ctx)
			ctx, stop := context.WithCancel(w.ctx)
			p.Start(ctx)
			return p, stop
		}
		t.Run("the platform answers in time", func(t *testing.T) { // case A
			w := newWorld(t)
			post := w.duePost(w.page, func(p *domain.Post) { p.Comments = []domain.PostComment{{Content: "one"}} })
			sending, answer := make(chan struct{}), make(chan struct{})
			w.site.publish = func(ctx context.Context, _ domain.PublishRequest, accept func() string) (*domain.PublishResult, error) {
				close(sending)
				<-answer
				if ctx.Err() != nil {
					return stepWith("", ctx.Err())
				}
				return stepWith(accept(), nil)
			}
			p, stop := start(w, func(l *worker.Limits) {})
			<-sending
			stop()
			time.AfterFunc(50*time.Millisecond, func() { close(answer) })
			p.Stop()
			w.wantRest(post.ID, sentOnce, noticePublished)
			if w.site.comments["one"] != 1 {
				t.Fatalf("comments %v", w.site.comments)
			}
		})
		t.Run("the platform does not answer", func(t *testing.T) {
			w := newWorld(t)
			post := w.duePost(w.page, nil)
			sending := make(chan struct{})
			w.site.publish = func(ctx context.Context, _ domain.PublishRequest, _ func() string) (*domain.PublishResult, error) {
				close(sending)
				<-ctx.Done()
				return stepWith("", ctx.Err())
			}
			p, stop := start(w, func(l *worker.Limits) { l.Stop = 30 * time.Millisecond })
			<-sending
			stop()
			p.Stop()
			w.wantRest(post.ID, unknownNone, noticeUnknown)
			if !strings.Contains(w.site.texts[0], "PostPilot bị ngắt giữa lúc đăng") {
				t.Fatalf("notice %q", w.site.texts[0])
			}
			if err := p.PublishDirect(w.ctx, w.read(post.ID)); !errors.Is(err, worker.ErrNoSlot) {
				t.Fatalf("a stopped process took a run: %v", err)
			}
		})
		t.Run("before anything was sent the post is planned again", func(t *testing.T) {
			w := newWorld(t)
			post := w.duePost(w.page, nil)
			uploading := make(chan struct{})
			w.site.publish = func(ctx context.Context, _ domain.PublishRequest, _ func() string) (*domain.PublishResult, error) {
				close(uploading)
				<-ctx.Done()
				return stepWith("", domain.NothingPublic(ctx.Err()))
			}
			p, stop := start(w, func(l *worker.Limits) { l.Stop = 30 * time.Millisecond })
			<-uploading
			stop()
			p.Stop()
			got := w.read(post.ID)
			if got.Status != domain.PostStatusFailed || got.NextRetryAt == nil || got.OutcomeUnknown || got.RetryCount != 1 || len(w.site.notices) != 0 {
				t.Fatalf("%s, notices %q", w.state(post.ID), w.site.notices)
			}
		})
		for name, saved := range map[string]bool{"an open publication is continued later": true, "a handle that arrives after the stop is stored": false} {
			t.Run(name, func(t *testing.T) {
				w := newWorld(t)
				post := w.duePost(w.page, nil)
				uploading := make(chan struct{})
				w.site.publish = func(ctx context.Context, req domain.PublishRequest, _ func() string) (*domain.PublishResult, error) {
					if saved {
						if err := req.SaveHandle(secretHandle); err != nil {
							return nil, err
						}
					}
					close(uploading)
					<-ctx.Done()
					if !saved {
						if err := req.SaveHandle(secretHandle); err != nil {
							return nil, err
						}
					}
					return stepWith("", ctx.Err())
				}
				p, stop := start(w, func(l *worker.Limits) { l.Stop = 30 * time.Millisecond })
				<-uploading
				stop()
				p.Stop()
				w.wantEnd(post.ID, ends{status: domain.PostStatusFailed, retries: 1, retryIn: time.Minute, message: "context canceled", handle: true})
				w.site.publish = isOut
				w.age(2 * time.Minute)
				w.tick(w.healthy())
				w.wantEnd(post.ID, ends{status: domain.PostStatusPublished, retries: 1, retryIn: -time.Minute, notice: noticePublished}) // the plan it came from stays
			})
		}
		t.Run("a question cut by the stop is asked again", func(t *testing.T) {
			w := newWorld(t)
			post := w.waiting(nil)
			asking := make(chan struct{})
			w.site.publish = func(ctx context.Context, _ domain.PublishRequest, _ func() string) (*domain.PublishResult, error) {
				close(asking)
				<-ctx.Done()
				return stepWith("", ctx.Err())
			}
			p := w.healthy(func(l *worker.Limits) { l.Stop = 30 * time.Millisecond })
			ctx, stop := context.WithCancel(w.ctx)
			p.PollTick(ctx)
			<-asking
			stop()
			p.Stop()
			w.site.publish = isOut
			w.age(3 * time.Minute)
			w.poll(w.healthy())
			w.wantEnd(post.ID, ends{status: domain.PostStatusPublished, notice: noticePublished})
		})
		t.Run("comments cut by the stop are stored as failed", func(t *testing.T) {
			w := newWorld(t)
			post := w.duePost(w.page, func(p *domain.Post) { p.Comments = []domain.PostComment{{Content: "one"}, {Content: "two"}} })
			listed := make(chan struct{})
			p, stop := start(w, func(l *worker.Limits) { l.Stop, l.CommentDelays = 30*time.Millisecond, []time.Duration{time.Minute} },
				map[string]func(){"ListPostComments": func() { close(listed) }})
			<-listed
			stop()
			p.Stop()
			w.wantRest(post.ID, sentOnce, "⚠️ Đã đăng")
			comments, err := w.store.ListPostComments(w.ctx, post.ID)
			if err != nil || len(comments) != 2 || comments[0].Status != domain.CommentFailed || comments[1].Status != domain.CommentFailed {
				t.Fatalf("comments %+v %v", comments, err)
			}
		})
		t.Run("a job that arrives after the stop is not lost", func(t *testing.T) { // case B
			w := newWorld(t)
			post := w.duePost(w.page, nil)
			waiting, reply := make(chan struct{}), make(chan struct{})
			w.queue = lateQueue(t, w.queued(w.healthy()), waiting, reply)
			p, stop := start(w, func(l *worker.Limits) {})
			<-waiting
			stop()
			time.AfterFunc(30*time.Millisecond, func() { close(reply) })
			p.Stop()
			w.wantRest(post.ID, sentOnce, noticePublished)
		})
	})
}

// lateQueue is a Redis server whose first BRPOP for the fast tier gets the job only after reply; every other request finds
// nothing. waiting is closed when that BRPOP has arrived.
func lateQueue(t *testing.T, job domain.PublishJobPayload, waiting, reply chan struct{}) *redis.Client {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	raw, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	serve := func(conn net.Conn) {
		defer conn.Close()
		request, in := []string{}, bufio.NewReader(conn)
		var parts int
		_, _ = fmt.Fscanf(in, "*%d\r\n", &parts)
		for range parts {
			_, _ = in.ReadString('\n') // length
			part, _ := in.ReadString('\n')
			request = append(request, strings.TrimSpace(part))
		}
		answer := "$-1\r\n"
		if len(request) > 1 && request[0] == "BRPOP" {
			answer = "*-1\r\n"
			if request[1] == redis.QueueKeyFast {
				once.Do(func() {
					close(waiting)
					<-reply
					answer = fmt.Sprintf("*2\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n", len(request[1]), request[1], len(raw), raw)
				})
			}
			time.Sleep(5 * time.Millisecond)
		}
		_, _ = conn.Write([]byte(answer))
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serve(conn)
		}
	}()
	return redis.NewClient(listener.Addr().String(), "", 0)
}
