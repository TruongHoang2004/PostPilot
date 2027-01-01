package database_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// How a post is sent: found by the due scan and taken from the queue, or by a person who waits for it. Then the platform
// is asked until it has finished.
var origins = map[string]func(w *world, p *process, id string){
	"due": func(w *world, p *process, _ string) { p.sched.ScanAndEnqueueDuePosts(w.ctx); w.drain(p); w.askFor(p) },
	"publish now": func(w *world, p *process, id string) {
		post, err := p.store.GetPostByID(w.ctx, id)
		if err == nil {
			post, err = p.store.QueuePost(w.ctx, id, post.PublishRun, time.Now().UTC())
		}
		if err == nil {
			_ = p.PublishDirect(w.ctx, post)
		}
		w.askFor(p)
	},
}

func (w *world) askFor(p *process) {
	for range 3 {
		p.stopIfDead()
		if w.site.kind != plain {
			w.age(45 * time.Second)
			w.poll(p)
		}
	}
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
	refusedNone = resting{domain.PostStatusFailed, false, 0}
)

// endAfter is how a post must end after a fault at one of the calls.
func endAfter(kind string, calls []string, f fault) resting {
	name, at := f.name, f.at
	if name == "" {
		name = calls[f.at]
	}
	start, saved, stored := slices.Index(calls, "StartPost"), slices.Index(calls, "SavePublishHandle"), slices.Index(calls, "MarkPostPublished")
	request := slices.Index(calls, map[string]string{plain: "Publish", session: "Begin", announced: "Begin"}[kind])
	sentWithoutTrace := map[string]resting{plain: unknownSent, session: unknownNone, announced: unknownSent}[kind]
	switch f.kind {
	case dieBefore, dieAfter:
		done := at // so many calls have taken effect
		if f.kind == dieAfter {
			done++
		}
		traced := saved // from here on another process can go on
		if kind == plain {
			traced = stored
		}
		switch {
		case done <= start || done > traced:
			return sentOnce
		case done <= request:
			return unknownNone
		}
		return sentWithoutTrace
	case failUnwritten, writeThenFail:
		switch {
		case name == "Begin" && kind == session:
			return refusedNone // nothing can be public yet
		case at == request && f.name == "" && f.kind == writeThenFail:
			return unknownSent
		case at == request && f.name == "":
			return unknownNone
		case f.name == "SavePublishHandle", f.name == "MarkPostPublished" && kind == plain: // failing until the run gives up
			return sentWithoutTrace
		}
	}
	return sentOnce
}

// T1: whatever fails or dies at any point, a post is public at most once, it never stays in flight, and nobody is left
// without a notice unless the process died while it was sending one.
func TestNoFaultSendsAPostTwice(t *testing.T) {
	onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		for _, kind := range siteKinds {
			for origin, send := range origins {
				testFaults(t, newWorld, kind, origin, send)
			}
		}
	})
}

func testFaults(t *testing.T, newWorld func(*testing.T) *world, kind, origin string, send func(*world, *process, string)) {
	scenario := func(t *testing.T, f fault) (*world, *domain.Post, []string) {
		w := newWorld(t)
		w.site.kind = kind
		post := w.duePost(w.page, func(p *domain.Post) { p.Comments = []domain.PostComment{{Content: "one"}, {Content: "two"}} })
		a := w.process(f)
		a.do(t, func() { send(w, a, post.ID) })
		calls := a.log()
		return w, w.settle(post.ID), calls
	}
	w, post, calls := scenario(t, fault{at: -1})
	if got := (resting{post.Status, post.OutcomeUnknown, len(w.site.public)}); got != sentOnce || !slices.Equal(w.site.notices, []string{noticePublished}) {
		t.Fatalf("%s, %s without a fault: %+v %q", kind, origin, got, w.site.notices)
	}
	t.Logf("%s, %s: %s", kind, origin, strings.Join(calls, " "))
	if stored := slices.Index(calls, "MarkPostPublished"); !slices.Contains([]string{"Publish", "Ask"}, calls[stored-1]) {
		t.Fatalf("%s comes between the answer of the platform and PUBLISHED", calls[stored-1])
	}
	var cases []fault
	for n := range calls {
		for _, k := range []faultKind{dieBefore, dieAfter, failUnwritten, writeThenFail, writeTwice} {
			if k != writeTwice || !slices.Contains([]string{"Publish", "Begin", "Finish", "Ask", "Comment", "Telegram"}, calls[n]) {
				cases = append(cases, fault{kind: k, at: n})
			}
		}
	}
	for _, name := range []string{"StartPost", "SavePublishHandle", "MarkPostAwaiting", "PlanPoll", "MarkPostPublished"} {
		if slices.Contains(calls, name) {
			cases = append(cases, fault{kind: failUnwritten, name: name})
		}
	}
	stored := slices.Index(calls, "MarkPostPublished")
	for _, f := range cases {
		title := fmt.Sprintf("%s/%s/%s/always %s", kind, origin, faultNames[f.kind], f.name)
		if f.name == "" {
			title = fmt.Sprintf("%s/%s/%s/%02d %s", kind, origin, faultNames[f.kind], f.at, calls[f.at])
		}
		t.Run(title, func(t *testing.T) {
			t.Parallel()
			want := endAfter(kind, calls, f)
			w, post, _ := scenario(t, f)
			if got := (resting{post.Status, post.OutcomeUnknown, len(w.site.public)}); got != want {
				t.Fatalf("ends as %+v, want %+v\n%s", got, want, w.state(post.ID))
			}
			if w.site.starts > 1 {
				t.Fatalf("the post was sent %d times", w.site.starts)
			}
			if post.HasPublishHandle() {
				t.Fatalf("the handle outlived the publication: %s", w.state(post.ID))
			}
			notice, name := map[resting]string{sentOnce: noticePublished, refusedNone: noticeFailed}[want], f.name
			if want.unknown {
				notice = noticeUnknown
			}
			if name == "" {
				name = calls[f.at]
			}
			diedLate := (f.kind == dieBefore && f.at > stored) || (f.kind == dieAfter && f.at >= stored) // PUBLISHED is stored, the rest is not done
			if len(w.site.notices) > 1 || (len(w.site.notices) == 0 && !diedLate && name != "Telegram") ||
				(len(w.site.notices) == 1 && w.site.notices[0] != notice && !strings.HasPrefix(w.site.notices[0], "⚠️ Đã đăng")) {
				t.Fatalf("notices %q, want one %q", w.site.notices, notice)
			}
			for _, c := range []string{"one", "two"} {
				n := w.site.comments[c]
				if want != sentOnce && n != 0 {
					t.Fatalf("comment %q was posted under a post nobody has confirmed", c)
				}
				if want == sentOnce && n != 1 && !diedLate && name != "Comment" && name != "ListPostComments" || n > 2 {
					t.Fatalf("comment %q was posted %d times", c, n)
				}
			}
		})
	}
}
