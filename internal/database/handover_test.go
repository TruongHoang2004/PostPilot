package database_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// Platforms that leave the last step to the owner of the account: who is told what and when, what becomes of a post nobody
// posts, and of one that is cancelled meanwhile.

const (
	noticeHandedOver = "📥 Đã gửi vào hộp thư Rotating"
	noticeNotPosted  = "⚠️ Chưa đăng trong app Rotating"
)

var handedOver = reply(domain.PublishResult{Pending: true, HandedOver: true}, nil)

// wantState checks what the studio shows.
func (w *world) wantState(id string, want domain.PublicationState, notices ...string) *domain.Post {
	w.t.Helper()
	post := w.read(id)
	if got := post.PublicationState(); got != want {
		w.t.Fatalf("%q, want %q: %s", got, want, w.state(id))
	}
	if !slices.Equal(w.site.notices, notices) {
		w.t.Fatalf("notices %q, want %q", w.site.notices, notices)
	}
	return post
}

func TestHandedOver(t *testing.T) {
	onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		w := newWorld(t)
		post := w.waiting(nil)
		w.site.publish = stillWorking
		w.poll(w.healthy())
		w.wantState(post.ID, "")
		w.site.publish = handedOver
		for range 3 {
			w.age(15 * time.Minute)
			w.poll(w.healthy())
			w.wantEnd(post.ID, ends{status: domain.PostStatusAwaitingPlatform, message: domain.HandedOverMessage, handle: true, notice: noticeHandedOver, pollIn: 2 * time.Minute})
			got := w.wantState(post.ID, domain.PublicationHandedOver, noticeHandedOver)
			if got.PublishRun != "run" || got.Unconfirmed() != post.Unconfirmed() || got.MayGiveUp() || got.CanEdit() {
				t.Fatalf("%s", w.state(post.ID))
			}
		}
		if want := "📥 Đã gửi vào hộp thư Rotating · Shop A\nMở thông báo trong app Rotating để đăng"; w.site.texts[0] != want {
			t.Fatalf("the operators read %q", w.site.texts[0])
		}
		for _, req := range w.site.requests {
			if !maps.Equal(req.Handle, secretHandle) {
				t.Fatalf("the adapter gets %v", req.Handle)
			}
		}
		if logs, err := w.store.ListPublishLogsByPost(w.ctx, post.ID); err != nil || len(logs) != 0 {
			t.Fatalf("%d steps logged, %v", len(logs), err)
		}
		w.site.publish = isOut
		w.age(15 * time.Minute)
		w.poll(w.healthy())
		w.wantEnd(post.ID, ends{status: domain.PostStatusPublished, notice: noticeHandedOver + "|" + noticePublished})
	})
}

// What an adapter saves later does not let the operators be told twice.
func TestHandedOverOnceForEveryPublication(t *testing.T) {
	onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		w := newWorld(t)
		post := w.waiting(nil)
		again := domain.PublishHandle{"publish_id": "secret-1-again"}
		w.site.publish = inTurn(handedOver, saving(again, handedOver), saving(domain.PublishHandle{}, handedOver), handedOver)
		for range 4 {
			w.poll(w.healthy())
			w.wantState(post.ID, domain.PublicationHandedOver, noticeHandedOver)
			w.age(time.Hour)
		}
		if got := w.site.requests[3].Handle; !maps.Equal(got, again) { // an adapter cannot give a publication up by saving nothing
			t.Fatalf("the adapter gets %v", got)
		}
		// Another publication of the same post is announced again.
		w.site.publish = died(refusal{code: 7, retryable: true})
		w.poll(w.healthy())
		w.site.publish = saving(domain.PublishHandle{"publish_id": "secret-2"}, handedOver)
		w.age(6 * time.Minute)
		w.tick(w.healthy())
		w.age(time.Minute)
		w.poll(w.healthy())
		w.wantState(post.ID, domain.PublicationHandedOver, noticeHandedOver, noticeHandedOver)
	})
}

func TestHandedOverWithoutTelegram(t *testing.T) {
	onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		t.Run("down, then back", func(t *testing.T) {
			w := newWorld(t)
			post := w.waiting(nil)
			w.site.publish = handedOver
			w.poll(w.process(fault{kind: failUnwritten, name: "Telegram"}))
			w.wantState(post.ID, domain.PublicationHandedOver)
			for range 2 {
				w.age(time.Minute)
				w.poll(w.healthy())
				w.wantState(post.ID, domain.PublicationHandedOver, noticeHandedOver)
			}
		})
		t.Run("switched off", func(t *testing.T) {
			w := newWorld(t)
			post := w.waiting(nil)
			w.site.publish, w.quiet = handedOver, true
			w.poll(w.healthy())
			w.wantState(post.ID, domain.PublicationHandedOver)
			w.quiet = false
			w.age(time.Minute)
			w.poll(w.healthy())
			w.wantState(post.ID, domain.PublicationHandedOver) // nobody wants to read it hours later
		})
	})
}

// The operators were told, TikTok then refused to say more, and a person has it asked again: the note comes back, and
// nobody is told twice.
func TestTheNoteOfAHandOverComesBack(t *testing.T) {
	onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		w := newWorld(t)
		post := w.stuck(domain.NotConfirmedBecause("refused (400)"), false)
		told := maps.Clone(secretHandle)
		told[".told"] = ""
		w.hold(post.ID, w.sealed(post, told))
		w.site.publish = handedOver
		w.person(post.ID, false)
		if got := w.wantState(post.ID, ""); got.Status != domain.PostStatusAwaitingPlatform {
			t.Fatal(w.state(post.ID))
		}
		w.age(time.Minute)
		w.poll(w.healthy())
		w.wantState(post.ID, domain.PublicationHandedOver)
	})
}

// Whatever fails or dies while a hand-over is noted: the operators are told, and nobody starts anything.
func TestNoFaultHidesAHandOver(t *testing.T) {
	onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		scenario := func(t *testing.T, f fault) (*world, *domain.Post, []string) {
			w := newWorld(t)
			post := w.waiting(func(p *domain.Post) { p.Status = domain.PostStatusPendingApproval }) // approved: the worker looks at its files again
			w.site.publish = handedOver
			a := w.process(f)
			a.do(t, func() { w.poll(a) })
			calls := a.log()
			for range 3 {
				w.age(15 * time.Minute)
				b := w.healthy()
				b.do(t, func() { w.tick(b) })
			}
			return w, post, calls
		}
		w, post, calls := scenario(t, fault{at: -1})
		w.wantState(post.ID, domain.PublicationHandedOver, noticeHandedOver)
		told, marked, noted := slices.Index(calls, "Telegram"), slices.Index(calls, "SavePublishHandle"), slices.Index(calls, "MarkPostHandedOver")
		if looked := slices.Index(calls, "FindMediaAssets"); looked < 0 || noted < looked || told < noted || marked < told {
			t.Fatalf("calls %q", calls)
		}
		for n, name := range calls {
			for _, k := range []faultKind{dieBefore, dieAfter, failUnwritten, writeThenFail, writeTwice} {
				if k == writeTwice && name == "Telegram" {
					continue
				}
				t.Run(fmt.Sprintf("%s/%02d %s", faultNames[k], n, name), func(t *testing.T) {
					t.Parallel()
					w, post, _ := scenario(t, fault{kind: k, at: n})
					if state := w.read(post.ID).PublicationState(); state != domain.PublicationHandedOver || w.site.starts != 0 {
						t.Fatalf("%s after %d starts", w.state(post.ID), w.site.starts)
					}
					// Twice only if the message was out, and nobody could note it.
					lost := n == told && (k == dieAfter || k == writeThenFail) || n == marked && k == dieBefore
					want := []string{noticeHandedOver}
					if lost {
						want = append(want, noticeHandedOver)
					}
					if !slices.Equal(w.site.notices, want) {
						t.Fatalf("notices %q, want %q", w.site.notices, want)
					}
				})
			}
		}
	})
}

// After 24 hours the last answer decides whether PostPilot knows where the post is.
func TestNobodyPostsIt(t *testing.T) {
	notPosted := ends{status: domain.PostStatusFailed, retries: 1, message: domain.NotPostedMessage, handle: true}
	notConfirmed := ends{status: domain.PostStatusFailed, retries: 1, message: domain.NotConfirmedMessage, handle: true}
	const reason = "\nLý do: video nằm trong hộp thư Rotating hơn 24 giờ"
	for name, tc := range map[string]struct {
		answers []publishScript
		want    ends
		notice  string
		state   domain.PublicationState
	}{
		"still in the inbox":      {[]publishScript{handedOver, handedOver}, notPosted, noticeHandedOver + "|" + noticeNotPosted, domain.PublicationNotPosted},
		"seen there in the end":   {[]publishScript{stillWorking, handedOver}, notPosted, noticeNotPosted, domain.PublicationNotPosted},
		"no answer in the end":    {[]publishScript{handedOver, reset}, notConfirmed, noticeHandedOver + "|" + noticeUnknown, domain.PublicationNotConfirmed},
		"it was never in there":   {[]publishScript{stillWorking, stillWorking}, notConfirmed, noticeUnknown, domain.PublicationNotConfirmed},
		"posted at the last hour": {[]publishScript{handedOver, isOut}, ends{status: domain.PostStatusPublished}, noticeHandedOver + "|" + noticePublished, ""},
	} {
		t.Run(name, func(t *testing.T) {
			onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
				w := newWorld(t)
				post := w.waiting(nil)
				w.site.publish = inTurn(tc.answers...)
				w.poll(w.healthy())
				w.age(24 * time.Hour)
				w.poll(w.healthy())
				tc.want.notice = tc.notice
				w.wantEnd(post.ID, tc.want)
				got := w.read(post.ID)
				if got.PublicationState() != tc.state || got.MayGiveUp() != (tc.state != "") || got.CanEdit() || got.CanUnschedule() || got.CanCancel() != (tc.state != "") {
					t.Fatalf("%q: %s", got.PublicationState(), w.state(post.ID))
				}
				if last := w.site.texts[len(w.site.texts)-1]; strings.HasSuffix(last, reason) != (tc.state == domain.PublicationNotPosted) {
					t.Fatalf("the operators read %q", last)
				}
			})
		})
	}
}

// What a person can do with a post that nobody has posted, and with one that turns out to be in the inbox.
func TestAskedAndSentAgainAfterTheInbox(t *testing.T) {
	const failed = domain.PostStatusFailed
	second := domain.PublishHandle{"publish_id": "second"}
	notPosted := ends{status: failed, retries: 1, message: domain.NotPostedMessage, handle: true, notice: noticeNotPosted}
	noAnswer := ends{status: failed, retries: 1, message: domain.NotPostedMessage, handle: true, notice: noticeUnknown}
	public := ends{status: domain.PostStatusPublished, retries: 1, notice: noticePublished}
	waits := ends{status: domain.PostStatusAwaitingPlatform, retries: 1, handle: true, pollIn: 30 * time.Second}
	doubted := waits
	doubted.unknown = true
	asked, started := []string{"ask secret-1"}, []string{"ask secret-1", "start"}
	for name, tc := range map[string]struct {
		before  string
		anew    bool
		answers []publishScript
		want    ends
		calls   []string
	}{
		"asked: posted":             {before: domain.NotPostedMessage, answers: []publishScript{isOut}, want: public, calls: asked},
		"asked: still there":        {before: domain.NotPostedMessage, answers: []publishScript{handedOver}, want: notPosted, calls: asked},
		"asked: no answer":          {before: domain.NotPostedMessage, answers: []publishScript{reset}, want: noAnswer, calls: asked},
		"asked: thrown away":        {before: domain.NotPostedMessage, answers: []publishScript{died(refusal{code: 8})}, want: ends{status: failed, retries: 2, code: 8, message: "refused (8)", notice: noticeFailed}, calls: asked},
		"asked: unclear, now there": {before: domain.NotConfirmedMessage, answers: []publishScript{handedOver}, want: notPosted, calls: asked},
		"asked: refused, now there": {before: domain.NotConfirmedBecause("refused (400)"), answers: []publishScript{handedOver}, want: waits, calls: asked},
		"sent: posted":              {before: domain.NotPostedMessage, anew: true, answers: []publishScript{isOut}, want: public, calls: asked},
		"sent: still there":         {before: domain.NotPostedMessage, anew: true, answers: []publishScript{handedOver, saving(second, stillWorking)}, want: doubted, calls: started},
		"sent: no answer":           {before: domain.NotPostedMessage, anew: true, answers: []publishScript{reset}, want: noAnswer, calls: asked},
		"sent: thrown away":         {before: domain.NotPostedMessage, anew: true, answers: []publishScript{died(refusal{code: 8}), isOut}, want: public, calls: started},
		"sent: unclear, now there":  {before: domain.NotConfirmedMessage, anew: true, answers: []publishScript{handedOver, saving(second, stillWorking)}, want: doubted, calls: started},
		"sent: refused, now there":  {before: domain.NotConfirmedBecause("refused (400)"), anew: true, answers: []publishScript{handedOver}, want: waits, calls: asked},
	} {
		t.Run(name, func(t *testing.T) {
			onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
				w := newWorld(t)
				post := w.stuck(tc.before, false)
				w.site.publish = inTurn(tc.answers...)
				w.person(post.ID, tc.anew)
				w.wantEnd(post.ID, tc.want)
				if got := w.calls(); !slices.Equal(got, tc.calls) {
					t.Fatalf("the platform got %q, want %q", got, tc.calls)
				}
				if w.read(post.ID).Status != domain.PostStatusAwaitingPlatform {
					return
				}
				// It is announced to the owner of the account as soon as it is there.
				w.site.publish = handedOver
				w.age(time.Minute)
				w.poll(w.healthy())
				w.wantState(post.ID, domain.PublicationHandedOver, noticeHandedOver)
			})
		})
	}
}

// A cancelled post is not asked about any more, and what is learnt about it too late changes nothing: unless it is out.
func TestCancelledWhileThePlatformWaits(t *testing.T) {
	t.Run("before and after the hand-over", func(t *testing.T) {
		onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
			for _, answer := range []publishScript{stillWorking, handedOver} {
				w := newWorld(t)
				post := w.waiting(nil)
				w.site.publish = answer
				w.poll(w.healthy())
				asked, told := len(w.site.requests), slices.Clone(w.site.notices)
				if err := w.store.CancelAwaitingPost(w.ctx, post.ID, "run"); err != nil {
					t.Fatal(err)
				}
				w.wantEnd(post.ID, ends{status: domain.PostStatusCancelled, notice: strings.Join(told, "|")})
				for range 3 {
					w.age(25 * time.Hour)
					w.tick(w.healthy())
				}
				w.wantEnd(post.ID, ends{status: domain.PostStatusCancelled, notice: strings.Join(told, "|")})
				if len(w.site.requests) != asked {
					t.Fatalf("asked %d times after it was cancelled", len(w.site.requests)-asked)
				}
			}
		})
	})
	cancelled := ends{status: domain.PostStatusCancelled}
	cancelling := func(w *world, post *domain.Post, answer publishScript) publishScript {
		return func(ctx context.Context, req domain.PublishRequest, accept func() string) (*domain.PublishResult, error) {
			if err := w.store.CancelAwaitingPost(w.ctx, post.ID, "run"); err != nil {
				return nil, errors.New("not cancelled")
			}
			return answer(ctx, req, accept)
		}
	}
	t.Run("handed over before, but the operators do not know yet", func(t *testing.T) {
		onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
			w := newWorld(t)
			post := w.waiting(nil)
			w.site.publish = handedOver
			w.poll(w.process(fault{kind: failUnwritten, name: "Telegram"}))
			w.wantState(post.ID, domain.PublicationHandedOver)
			w.age(time.Minute)
			w.site.publish = cancelling(w, post, handedOver)
			w.poll(w.healthy())
			w.wantEnd(post.ID, cancelled)
		})
	})
	for name, tc := range map[string]struct {
		answer publishScript
		want   ends
	}{
		"handed over":         {handedOver, cancelled},
		"still working":       {stillWorking, cancelled},
		"no answer":           {reset, cancelled},
		"failed":              {died(refusal{code: 8}), cancelled},
		"forgotten":           {forgotten, cancelled},
		"posted all the same": {isOut, ends{status: domain.PostStatusPublished, notice: noticePublished}},
	} {
		t.Run("while it is asked about: "+name, func(t *testing.T) {
			onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
				w := newWorld(t)
				post := w.waiting(nil)
				w.site.publish = cancelling(w, post, tc.answer)
				w.poll(w.healthy())
				w.wantEnd(post.ID, tc.want)
			})
		})
	}
}
