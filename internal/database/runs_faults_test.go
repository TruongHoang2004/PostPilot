package database_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// How a post is sent: found by the due scan and taken from the queue, or by a person who waits for it.
var origins = map[string]func(w *world, p *process, id string){
	"due": func(w *world, p *process, _ string) { p.sched.ScanAndEnqueueDuePosts(w.ctx); w.drain(p) },
	"publish now": func(w *world, p *process, id string) {
		post, err := p.store.GetPostByID(w.ctx, id)
		if err == nil {
			post, err = p.store.QueuePost(w.ctx, id, post.PublishRun, time.Now().UTC())
		}
		if err == nil {
			_ = p.PublishDirect(w.ctx, post)
		}
	},
}

// resting is how a post ends for good and what became public.
type resting struct {
	status  string
	unknown bool
	public  int
}

var (
	sentOnce    = resting{domain.PostStatusPublished, false, 1}
	unknownSent = resting{domain.PostStatusFailed, true, 1}
	unknownNone = resting{domain.PostStatusFailed, true, 0}
)

// plainEnd is the expected end on a platform that publishes in one request, like Facebook.
func plainEnd(calls []string, f fault) resting {
	name := f.name
	if name == "" {
		name = calls[f.at]
	}
	at := slices.Index(calls, name)
	if f.name == "" {
		at = f.at
	}
	start, publish, stored := slices.Index(calls, "StartPost"), slices.Index(calls, "Publish"), slices.Index(calls, "MarkPostPublished")
	switch f.kind {
	case dieBefore, dieAfter:
		done := at // calls that took effect: all before done
		if f.kind == dieAfter {
			done++
		}
		switch {
		case done <= start:
			return sentOnce
		case done <= publish:
			return unknownNone
		case done <= stored:
			return unknownSent
		}
	case failUnwritten:
		if name == "Publish" {
			return unknownNone
		}
		if f.name == "MarkPostPublished" { // failing until the run gives up
			return unknownSent
		}
	case writeThenFail:
		if name == "Publish" {
			return unknownSent
		}
	}
	return sentOnce
}

// T1: whatever fails or dies at any point, a post is public at most once, it never stays in flight, and nobody is left
// without a notice unless the process died while it was sending one.
func TestNoFaultSendsAPostTwice(t *testing.T) {
	onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		for origin, send := range origins {
			scenario := func(t *testing.T, f fault) (*world, *domain.Post, []string) {
				w := newWorld(t)
				post := w.duePost(w.page, func(p *domain.Post) { p.Comments = []domain.PostComment{{Content: "one"}, {Content: "two"}} })
				a := w.process(f)
				a.do(t, func() { send(w, a, post.ID) })
				calls := a.log()
				return w, w.settle(post.ID), calls
			}
			w, post, calls := scenario(t, fault{at: -1})
			if got := (resting{post.Status, post.OutcomeUnknown, len(w.site.public)}); got != sentOnce || !slices.Equal(w.site.notices, []string{"✅ Đã đăng"}) {
				t.Fatalf("%s without a fault: %+v %q", origin, got, w.site.notices)
			}
			t.Logf("%s: %s", origin, strings.Join(calls, " "))
			var cases []fault
			for n := range calls {
				for _, kind := range []faultKind{dieBefore, dieAfter, failUnwritten, writeThenFail, writeTwice} {
					if kind != writeTwice || !slices.Contains([]string{"Publish", "Comment", "Telegram"}, calls[n]) {
						cases = append(cases, fault{kind: kind, at: n})
					}
				}
			}
			for _, name := range []string{"StartPost", "MarkPostPublished"} {
				cases = append(cases, fault{kind: failUnwritten, name: name})
			}
			for _, f := range cases {
				title := fmt.Sprintf("%s/%s/always %s", origin, faultNames[f.kind], f.name)
				if f.name == "" {
					title = fmt.Sprintf("%s/%s/%02d %s", origin, faultNames[f.kind], f.at, calls[f.at])
				}
				t.Run(title, func(t *testing.T) {
					t.Parallel()
					want := plainEnd(calls, f)
					w, post, _ := scenario(t, f)
					if got := (resting{post.Status, post.OutcomeUnknown, len(w.site.public)}); got != want {
						t.Fatalf("ends as %+v, want %+v\n%s", got, want, w.state(post.ID))
					}
					if w.site.starts > 1 {
						t.Fatalf("the post was sent %d times", w.site.starts)
					}
					notice, name := "✅ Đã đăng", f.name
					if name == "" {
						name = calls[f.at]
					}
					if want.unknown {
						notice = "⚠️ Chưa rõ đã đăng hay chưa"
					}
					died := f.kind == dieBefore || f.kind == dieAfter
					silent := died && !want.unknown && f.at > slices.Index(calls, "StartPost") || name == "Telegram"
					if len(w.site.notices) > 1 || (len(w.site.notices) == 0 && !silent) || (len(w.site.notices) == 1 && w.site.notices[0] != notice && !strings.HasPrefix(w.site.notices[0], "⚠️ Đã đăng")) {
						t.Fatalf("notices %q, want one %q", w.site.notices, notice)
					}
					for _, c := range []string{"one", "two"} {
						n := w.site.comments[c]
						if want.unknown && n != 0 {
							t.Fatalf("comment %q was posted under a post nobody has confirmed", c)
						}
						if !want.unknown && n != 1 && !died && name != "Comment" && name != "ListPostComments" || n > 2 {
							t.Fatalf("comment %q was posted %d times", c, n)
						}
					}
				})
			}
		}
	})
}
