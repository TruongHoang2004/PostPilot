package database_test

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/worker"
)

// Posts whose platform does not confirm the publication: what asking again and sending again make of them, and when a
// second publication is started.

// inTurn answers the calls of one post one after the other. The last answer is repeated.
func inTurn(answers ...publishScript) publishScript {
	n := 0
	return func(ctx context.Context, req domain.PublishRequest, accept func() string) (*domain.PublishResult, error) {
		answer := answers[min(n, len(answers)-1)]
		n++
		return answer(ctx, req, accept)
	}
}

// person runs the post as an approver has it asked about, or sent again. It returns the process that did.
func (w *world) person(id string, anew bool) *process {
	w.t.Helper()
	queued, err := w.store.QueuePost(w.ctx, id, w.read(id).PublishRun, time.Now().UTC())
	if err != nil {
		w.t.Fatal(err)
	}
	job := queued.Job(time.Now().UTC())
	job.Anew = anew
	p := w.healthy()
	_ = p.ProcessJob(w.ctx, job)
	return p
}

// calls are the calls the platform got: "ask" goes on with an open publication, "start" does not.
func (w *world) calls() (calls []string) {
	for _, req := range w.site.requests {
		if len(req.Handle) == 0 {
			calls = append(calls, "start")
		} else {
			calls = append(calls, "ask "+req.Handle["publish_id"])
		}
	}
	return calls
}

func TestAskedAndSentAgain(t *testing.T) {
	const failed, unsure = domain.PostStatusFailed, "outcome unknown: "
	second := domain.PublishHandle{"publish_id": "second"}
	kept := ends{status: failed, retries: 1, message: domain.NotConfirmedMessage, handle: true, notice: noticeUnknown}
	public := ends{status: domain.PostStatusPublished, retries: 1, notice: noticePublished}
	waits := ends{status: domain.PostStatusAwaitingPlatform, retries: 1, handle: true, pollIn: 30 * time.Second}
	doubted := waits
	doubted.unknown = true
	asked, started := []string{"ask secret-1"}, []string{"ask secret-1", "start"}
	refused := reply(domain.PublishResult{}, refusal{code: 400})
	refusedForNow, refusedToken := reply(domain.PublishResult{}, refusal{code: 503, retryable: true}), reply(domain.PublishResult{}, refusal{code: 190, token: true})
	limitedRefusal := limited{refusal{code: 4, retryable: true}, domain.Limit{Scope: domain.LimitChannel, Wait: 10 * time.Minute}}
	renewable := func(w *world) { w.connect(w.page.ExternalID, cred{access: "old", refresh: "refresh-1"}) }
	for name, tc := range map[string]struct {
		anew    bool
		unknown bool // sent again before
		change  func(w *world)
		answers []publishScript // one after the other; the last one is repeated
		want    ends
		calls   []string
	}{
		"asked: it is out":        {answers: []publishScript{isOut}, want: public, calls: asked},
		"asked: still working":    {answers: []publishScript{stillWorking}, want: kept, calls: asked},
		"asked: fault":            {answers: []publishScript{reset}, want: kept, calls: asked},
		"asked: refused":          {answers: []publishScript{refused}, want: kept, calls: asked},
		"asked: it goes on":       {answers: []publishScript{saving(second, stillWorking)}, want: waits, calls: asked},
		"asked: it went on":       {answers: []publishScript{saving(second, reset)}, want: ends{status: failed, retries: 2, retryIn: 5 * time.Minute, message: "connection reset", handle: true}, calls: asked},
		"asked: not known":        {answers: []publishScript{forgotten}, want: ends{status: failed, retries: 2, message: unsure + "status: publication outcome unknown", unknown: true, notice: noticeUnknown}, calls: asked},
		"asked: dead":             {answers: []publishScript{died(refusal{code: 8})}, want: ends{status: failed, retries: 2, code: 8, message: "refused (8)", notice: noticeFailed}, calls: asked},
		"asked: dead, retryable":  {answers: []publishScript{died(refusal{code: 9, retryable: true}), isOut}, want: ends{status: failed, retries: 2, code: 9, message: "refused (9)", notice: noticeFailed}, calls: asked},
		"asked: dead, limited":    {answers: []publishScript{died(limitedRefusal), isOut}, want: ends{status: failed, retries: 1, code: 429, message: "refused (4)", notice: noticeFailed}, calls: asked},
		"asked: refused for now":  {answers: []publishScript{refusedForNow}, want: kept, calls: asked},
		"asked: token refused":    {change: renewable, answers: []publishScript{refusedToken}, want: kept, calls: asked},
		"asked: disconnected":     {change: func(w *world) { disconnect(w, "") }, answers: []publishScript{isOut}, want: func() ends { e := kept; e.notice = noticeFailed; return e }()},
		"asked: wrong key":        {change: wrongKey, answers: []publishScript{isOut}, want: kept},
		"sent: it is out":         {anew: true, answers: []publishScript{isOut}, want: public, calls: asked},
		"sent: still working":     {anew: true, answers: []publishScript{stillWorking, saving(second, stillWorking)}, want: doubted, calls: started},
		"sent: refused":           {anew: true, answers: []publishScript{refused, saving(second, isOut)}, want: public, calls: started},
		"sent: not known":         {anew: true, answers: []publishScript{forgotten, isOut}, want: public, calls: started},
		"sent: dead":              {anew: true, answers: []publishScript{died(refusal{code: 8}), isOut}, want: public, calls: started},
		"sent: dead, limited":     {anew: true, answers: []publishScript{died(limitedRefusal), isOut}, want: ends{status: failed, retries: 1, code: 429, message: "refused (4)", retryIn: 10 * time.Minute}, calls: asked},
		"sent: refused for now":   {anew: true, answers: []publishScript{refusedForNow, isOut}, want: kept, calls: asked},
		"sent: token refused":     {anew: true, change: renewable, answers: []publishScript{refusedToken, isOut}, want: kept, calls: asked},
		"sent: it goes on":        {anew: true, answers: []publishScript{saving(second, stillWorking)}, want: waits, calls: asked},
		"sent: fault":             {anew: true, answers: []publishScript{reset}, want: kept, calls: asked},
		"sent: disconnected":      {anew: true, change: func(w *world) { disconnect(w, "") }, answers: []publishScript{isOut}, want: func() ends { e := kept; e.notice = noticeFailed; return e }()},
		"sent: the start fails":   {anew: true, answers: []publishScript{stillWorking, reply(domain.PublishResult{}, refusal{code: 7, retryable: true})}, want: ends{status: failed, retries: 2, code: 7, message: "refused (7)", unknown: true, notice: noticeFailed}, calls: started},
		"sent: the start is lost": {anew: true, answers: []publishScript{stillWorking, reset}, want: ends{status: failed, retries: 2, message: unsure + "connection reset", unknown: true, notice: noticeUnknown}, calls: started},
		"sent: once more":         {anew: true, unknown: true, answers: []publishScript{stillWorking, saving(second, stillWorking)}, want: doubted, calls: started},
		"asked: sent before":      {unknown: true, answers: []publishScript{stillWorking}, want: func() ends { e := kept; e.unknown = true; return e }(), calls: asked},
	} {
		t.Run(name, func(t *testing.T) {
			onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
				w := newWorld(t)
				post := w.stuck(domain.NotConfirmedMessage, tc.unknown)
				if tc.change != nil {
					tc.change(w)
				}
				w.site.publish = inTurn(tc.answers...)
				p := w.person(post.ID, tc.anew)
				w.wantEnd(post.ID, tc.want)
				if got := w.calls(); !slices.Equal(got, tc.calls) {
					t.Fatalf("the platform got %q, want %q", got, tc.calls)
				}
				if tc.want.message == domain.NotConfirmedMessage && w.read(post.ID).PublicationState() != domain.PublicationNotConfirmed {
					t.Fatalf("the state is gone: %s", w.state(post.ID))
				}
				p.Stop()
			})
		})
	}
}

// A publication the platform had refused to go on with, and works on after all, gets its 24 hours, and no second one
// beside it. The one that was not confirmed for 24 hours has had them: see TestAskedAndSentAgain.
func TestRefusedAndGoesOnAfterAll(t *testing.T) {
	for name, anew := range map[string]bool{"asked": false, "sent again": true} {
		t.Run(name, func(t *testing.T) {
			onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
				w := newWorld(t)
				post := w.stuck(domain.NotConfirmedBecause("refused (400)"), false)
				w.site.publish = stillWorking
				w.person(post.ID, anew)
				w.wantEnd(post.ID, ends{status: domain.PostStatusAwaitingPlatform, retries: 1, handle: true, pollIn: 30 * time.Second})
				w.site.publish = isOut
				w.age(time.Minute)
				w.poll(w.healthy())
				if got := w.read(post.ID); got.Status != domain.PostStatusPublished || !slices.Equal(w.calls(), []string{"ask secret-1", "ask secret-1"}) {
					t.Fatalf("%s after %q", w.state(post.ID), w.calls())
				}
			})
		})
	}
}

// stuck is a FAILED post with an open publication and this last error.
func (w *world) stuck(message string, unknown bool) *domain.Post {
	w.t.Helper()
	post := w.duePost(w.page, nil)
	w.force(post.ID, domain.PostStatusProcessing, "run", unknown)
	w.hold(post.ID, w.sealed(post, secretHandle))
	if err := w.store.MarkPostFailedOrRetry(w.ctx, post.ID, "run", domain.RunFailure{NewRun: "ended", RetryCount: 1, Message: message}); err != nil {
		w.t.Fatal(err)
	}
	return w.read(post.ID)
}

// The job of a question gets lost, days after the post was due: the platform is asked all the same. Any other post that
// late is not published any more.
func TestLateQuestionIsAsked(t *testing.T) {
	onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		for message, asked := range map[string]bool{
			domain.NotConfirmedMessage:                   true,
			domain.NotConfirmedBecause("refused (400)"):  true,
			domain.RecoveredOpenMessage:                  false,
			"outcome unknown: the run was interrupted":   false,
			"no: " + domain.NotConfirmedMessage + " (7)": false,
		} {
			w := newWorld(t)
			post := w.stuck(message, false)
			w.age(72 * time.Hour)
			due := w.read(post.ID).ScheduledAt
			if _, err := w.store.QueuePost(w.ctx, post.ID, post.PublishRun, due); err != nil {
				t.Fatal(err)
			}
			w.site.publish = isOut
			w.age(9 * time.Minute)
			w.tick(w.healthy())
			if got := w.read(post.ID); got.Status != domain.PostStatusQueued || len(w.calls()) != 0 {
				t.Fatalf("%s: touched after 9 minutes: %s", message, w.state(post.ID))
			}
			w.age(2 * time.Minute)
			w.tick(w.healthy())
			want, calls := domain.PostStatusFailed, []string(nil)
			if asked {
				want, calls = domain.PostStatusPublished, []string{"ask secret-1"}
			}
			if got := w.read(post.ID); got.Status != want || !slices.Equal(w.calls(), calls) {
				t.Errorf("%s: %s after %q", message, w.state(post.ID), w.calls())
			}
		}
	})
}

// A channel that was disconnected while the platform finished the post: connected again, the post becomes PUBLISHED, and
// sending it again does not publish it twice.
func TestDisconnectedForADay(t *testing.T) {
	for name, anew := range map[string]bool{"asked again": false, "sent again": true} {
		t.Run(name, func(t *testing.T) {
			onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
				w := newWorld(t)
				id := w.waiting(nil).ID
				disconnect(w, "")
				w.age(25 * time.Hour)
				w.poll(w.healthy())
				if post := w.read(id); !post.MayGiveUp() || post.OutcomeUnknown {
					t.Fatalf("after the 24 hours: %s", w.state(id))
				}
				// Still disconnected: nothing is asked, and nothing is forgotten.
				before := w.read(id)
				w.site.publish = isOut
				w.person(id, anew)
				if after := w.read(id); len(w.site.requests) != 0 || !after.MayGiveUp() || after.EncryptedPublishHandle != before.EncryptedPublishHandle || after.CanEdit() || after.CanUnschedule() {
					t.Fatalf("while the channel is disconnected: %s", w.state(id))
				}
				w.connect(w.page.ExternalID, cred{access: "again"})
				w.person(id, anew)
				if post := w.read(id); post.Status != domain.PostStatusPublished || !slices.Equal(w.calls(), []string{"ask secret-1"}) {
					t.Fatalf("connected again: %s after %q", w.state(id), w.calls())
				}
			})
		})
	}
}

// An upload session that the platform refuses for good is the end of the automatic attempts, but not of the post.
func TestRefusedForGood(t *testing.T) {
	onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		w := newWorld(t)
		post := w.duePost(w.page, nil)
		refused := reply(domain.PublishResult{}, refusal{code: 400})
		w.site.publish = inTurn(saving(secretHandle, refused), refused, refused, refused, isOut)
		for attempt := 1; attempt <= 3; attempt++ {
			w.person(post.ID, false)
			if got := w.read(post.ID); got.Status != domain.PostStatusFailed || (got.NextRetryAt == nil) != (attempt == 3) || got.MayGiveUp() != (attempt == 3) {
				t.Fatalf("after attempt %d: %s", attempt, w.state(post.ID))
			}
		}
		w.wantEnd(post.ID, ends{status: domain.PostStatusFailed, retries: 3, code: 400, message: "outcome unknown: not confirmed: refused (400)", handle: true, notice: noticeUnknown})
		w.person(post.ID, true)
		if got := w.read(post.ID); got.Status != domain.PostStatusPublished {
			t.Fatalf("sent again: %s", w.state(post.ID))
		}
		if got := strings.Join(w.calls(), ","); got != "start,ask secret-1,ask secret-1,ask secret-1,start" {
			t.Fatalf("the platform got %s", got)
		}
	})
}

// The worker dies while it asks about a publication for a person, and nobody hears that the platform has given it up.
// Recovery plans nothing: that would start another one, which the person has not decided.
func TestTheWorkerDiesDuringAQuestion(t *testing.T) {
	onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		w := newWorld(t)
		message := domain.NotConfirmedBecause("refused (403)")
		post := w.stuck(message, false)
		w.site.publish = inTurn(died(limited{refusal{code: 4, retryable: true}, domain.Limit{Scope: domain.LimitChannel, Wait: 10 * time.Minute}}), isOut)
		queued, err := w.store.QueuePost(w.ctx, post.ID, post.PublishRun, time.Now().UTC())
		if err != nil {
			t.Fatal(err)
		}
		a := w.process(fault{kind: dieBefore, name: "MarkPostFailedOrRetry"})
		a.do(t, func() { _ = a.ProcessJob(w.ctx, queued.Job(time.Now().UTC())) })
		for range 4 {
			w.age(16 * time.Minute)
			w.tick(w.healthy())
		}
		w.wantEnd(post.ID, ends{status: domain.PostStatusFailed, retries: 1, message: message, handle: true, notice: noticeUnknown})
		if got := w.calls(); !slices.Equal(got, []string{"ask secret-1"}) || !strings.Contains(w.site.texts[0], "PostPilot bị ngắt giữa lúc đăng") {
			t.Fatalf("the platform got %q, the operators %q", got, w.site.texts)
		}
	})
}

// The platform goes on with the publication after all, and the worker dies before that is stored. A handle that has changed
// tells: the post is an ordinary open one again and comes out by itself. The same handle tells nothing.
func TestTheWorkerDiesAfterItWentOn(t *testing.T) {
	further := domain.PublishHandle{"publish_id": "secret-1", "sent": "everything"}
	for name, saved := range map[string]domain.PublishHandle{"another handle": further, "the same handle": secretHandle, "the same handle, told": secretHandle} {
		for _, message := range []string{domain.NotConfirmedMessage, domain.NotConfirmedBecause("refused (403)")} {
			t.Run(name+": "+message, func(t *testing.T) {
				onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
					w := newWorld(t)
					post := w.stuck(message, false)
					if strings.HasSuffix(name, "told") { // the worker's own mark is not the adapter's
						told := maps.Clone(secretHandle)
						told[".told"] = ""
						w.hold(post.ID, w.sealed(post, told))
					}
					w.site.publish = inTurn(saving(saved, stillWorking), isOut)
					queued, err := w.store.QueuePost(w.ctx, post.ID, post.PublishRun, time.Now().UTC())
					if err != nil {
						t.Fatal(err)
					}
					a := w.process(fault{kind: dieBefore, name: "MarkPostAwaiting"})
					a.do(t, func() { _ = a.ProcessJob(w.ctx, queued.Job(time.Now().UTC())) })
					for range 4 {
						w.age(16 * time.Minute)
						w.tick(w.healthy())
					}
					if name != "another handle" {
						w.wantEnd(post.ID, ends{status: domain.PostStatusFailed, retries: 1, message: message, handle: true, notice: noticeUnknown})
						return
					}
					if got := w.read(post.ID); got.Status != domain.PostStatusPublished || !slices.Equal(w.calls(), []string{"ask secret-1", "ask secret-1"}) || !slices.Equal(w.site.notices, []string{noticePublished}) {
						t.Fatalf("%s after %q, the operators read %q", w.state(post.ID), w.calls(), w.site.notices)
					}
				})
			})
		}
	}
}

// A worker that is stopped after the question starts nothing, and forgets nothing.
func TestStoppedBeforeTheNewStart(t *testing.T) {
	onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		w := newWorld(t)
		post := w.stuck(domain.NotConfirmedMessage, false)
		asking := make(chan struct{})
		w.site.publish = func(ctx context.Context, req domain.PublishRequest, accept func() string) (*domain.PublishResult, error) {
			close(asking)
			<-ctx.Done()
			return &domain.PublishResult{Pending: true}, nil
		}
		queued, err := w.store.QueuePost(w.ctx, post.ID, post.PublishRun, time.Now().UTC())
		if err != nil {
			t.Fatal(err)
		}
		job := queued.Job(time.Now().UTC())
		job.Anew = true
		if err := w.queue.EnqueuePublishJob(w.ctx, job); err != nil {
			t.Fatal(err)
		}
		p := w.healthy(func(l *worker.Limits) { l.Stop = 10 * time.Millisecond })
		ctx, stop := context.WithCancel(w.ctx)
		p.Start(ctx)
		<-asking
		stop()
		p.Stop()
		if got := w.read(post.ID); !got.MayGiveUp() || got.OutcomeUnknown || got.EncryptedPublishHandle != post.EncryptedPublishHandle || len(w.site.requests) != 1 {
			t.Fatalf("%s after %q", w.state(post.ID), w.calls())
		}
	})
}

// Whatever fails or dies while a post is sent again, it is sent again at most once, and it never looks as if it could not
// be public.
func TestNoFaultSendsAPostAgainTwice(t *testing.T) {
	onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		scenario := func(t *testing.T, f fault) (*world, *domain.Post, []string) {
			w := newWorld(t)
			w.site.kind, w.site.stuck, w.site.open["secret-publication-1"], w.site.public = announced, "secret-publication-1", 0, []string{"ext-1"}
			post := w.duePost(w.page, nil)
			w.force(post.ID, domain.PostStatusProcessing, "run", false)
			w.hold(post.ID, w.sealed(post, domain.PublishHandle{"publish_id": "secret-publication-1"}))
			if err := w.store.MarkPostFailedOrRetry(w.ctx, post.ID, "run", domain.RunFailure{NewRun: "ended", RetryCount: 1, Message: domain.NotConfirmedMessage}); err != nil {
				t.Fatal(err)
			}
			a := w.process(f)
			a.do(t, func() {
				queued, err := a.store.QueuePost(w.ctx, post.ID, "ended", time.Now().UTC())
				if err != nil {
					return
				}
				job := queued.Job(time.Now().UTC())
				job.Anew = true
				_ = a.ProcessJob(w.ctx, job)
				w.askFor(a)
			})
			calls := a.log()
			b := w.process(fault{at: -1})
			for _, pause := range []time.Duration{16 * time.Minute, 16 * time.Minute, 16 * time.Minute, 16 * time.Minute, 25 * time.Hour, 16 * time.Minute} {
				w.age(pause)
				b.do(t, func() { w.tick(b) })
			}
			return w, w.read(post.ID), calls
		}
		w, post, calls := scenario(t, fault{at: -1})
		if post.Status != domain.PostStatusPublished || post.ExternalPostID != "ext-2" || w.site.starts != 1 {
			t.Fatalf("without a fault: %s after %d starts", w.state(post.ID), w.site.starts)
		}
		t.Logf("%s", strings.Join(calls, " "))
		if drop := slices.Index(calls, "DropPublishHandle"); drop < 1 || calls[drop+1] != "Begin" || !slices.Contains(calls[:drop], "Ask") {
			t.Fatalf("the publication is not given up between the question and the start: %q", calls)
		}
		for n, name := range calls {
			for _, k := range []faultKind{dieBefore, dieAfter, failUnwritten, writeThenFail, writeTwice} {
				if k == writeTwice && slices.Contains([]string{"Begin", "Ask", "Telegram"}, name) {
					continue
				}
				t.Run(fmt.Sprintf("%s/%02d %s", faultNames[k], n, name), func(t *testing.T) {
					t.Parallel()
					w, post, _ := scenario(t, fault{kind: k, at: n})
					if w.site.starts > 1 {
						t.Fatalf("sent again %d times", w.site.starts)
					}
					if post.Status == domain.PostStatusPublished && post.ExternalPostID == "ext-2" {
						return
					}
					if post.Status != domain.PostStatusFailed || !post.Unconfirmed() || post.CanEdit() || post.NextRetryAt != nil || w.site.starts == 1 && !post.OutcomeUnknown {
						t.Fatalf("rests after %d starts as %s", w.site.starts, w.state(post.ID))
					}
				})
			}
		}
	})
}
