package database_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/database"
	"github.com/TruongHoang2004/PostPilot/internal/database/pgdriver"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// The contract of the run operations, on both stores: who may move a post, and what recovery does with abandoned ones.

var postStatuses = []string{domain.PostStatusDraft, domain.PostStatusPendingApproval, domain.PostStatusScheduled, domain.PostStatusQueued, domain.PostStatusProcessing,
	domain.PostStatusAwaitingPlatform, domain.PostStatusPublished, domain.PostStatusFailed, domain.PostStatusRejected, domain.PostStatusCancelled}

// age lets time pass for the posts and files of the workspace.
func (e *credEnv) age(d time.Duration) {
	e.t.Helper()
	if e.postgres == nil {
		e.store.(*database.InMemoryStore).AgePosts(e.org, d)
		return
	}
	e.exec(`UPDATE posts SET updated_at = updated_at - $2::float8 * INTERVAL '1 second', scheduled_at = scheduled_at - $2::float8 * INTERVAL '1 second',
		next_retry_at = next_retry_at - $2::float8 * INTERVAL '1 second', reviewed_at = reviewed_at - $2::float8 * INTERVAL '1 second',
		awaiting_since = awaiting_since - $2::float8 * INTERVAL '1 second', next_poll_at = next_poll_at - $2::float8 * INTERVAL '1 second'
		WHERE organization_id = $1`, e.org, d.Seconds())
	e.exec(`UPDATE media_assets SET created_at = created_at - $2::float8 * INTERVAL '1 second' WHERE organization_id = $1`, e.org, d.Seconds())
}

func (e *credEnv) exec(query string, args ...any) {
	e.t.Helper()
	if _, err := e.postgres.ExecContext(e.t.Context(), query, args...); err != nil {
		e.t.Fatal(err)
	}
}

// force puts a post into a state, whether or not an operation leads there.
func (e *credEnv) force(id, status, run string, unknown bool) {
	e.t.Helper()
	if e.postgres == nil {
		e.store.(*database.InMemoryStore).ForcePost(id, func(p *domain.Post) { p.Status, p.PublishRun, p.OutcomeUnknown = status, run, unknown })
		return
	}
	e.exec(`UPDATE posts SET status=$2, publish_run=$3, outcome_unknown=$4::boolean, awaiting_since = CASE WHEN $2 = 'AWAITING_PLATFORM' THEN NOW() END,
		next_poll_at = CASE WHEN $2 = 'AWAITING_PLATFORM' THEN NOW() END WHERE id=$1`, id, status, run, unknown)
}

// hold puts a sealed publish handle on a post.
func (e *credEnv) hold(id, sealed string) {
	e.t.Helper()
	if e.postgres == nil {
		e.store.(*database.InMemoryStore).ForcePost(id, func(p *domain.Post) { p.EncryptedPublishHandle = sealed })
		return
	}
	e.exec("UPDATE posts SET encrypted_publish_handle=$2 WHERE id=$1", id, sealed)
}

// awaiting returns how long the post has waited for its platform and when the next question is due.
func (e *credEnv) awaiting(id string) (waited, next time.Duration, ok bool) {
	e.t.Helper()
	if e.postgres == nil {
		return e.store.(*database.InMemoryStore).Awaiting(id)
	}
	var since, due string
	if err := e.postgres.QueryRowContext(e.t.Context(), `SELECT COALESCE(EXTRACT(EPOCH FROM NOW() - awaiting_since)::text, ''), COALESCE(EXTRACT(EPOCH FROM next_poll_at - NOW())::text, '')
		FROM posts WHERE id=$1`, id).Scan(&since, &due); err != nil {
		e.t.Fatal(err)
	}
	if since == "" && due == "" {
		return 0, 0, false
	}
	for raw, d := range map[string]*time.Duration{since: &waited, due: &next} {
		s, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			e.t.Fatal(err)
		}
		*d = time.Duration(s * float64(time.Second))
	}
	return waited, next, true
}

// planned sets what CreatePost does not take: a used attempt and a planned retry.
func (e *credEnv) planned(id string, retries int, next *time.Time) {
	e.t.Helper()
	if e.postgres == nil {
		e.store.(*database.InMemoryStore).ForcePost(id, func(p *domain.Post) { p.RetryCount, p.NextRetryAt = retries, next })
		return
	}
	e.exec("UPDATE posts SET retry_count=$2, next_retry_at=$3 WHERE id=$1", id, retries, next)
}

func (e *credEnv) page() *domain.Channel {
	e.t.Helper()
	ch, err := e.store.UpsertChannel(e.ctx, &domain.Channel{Platform: rotating, ExternalID: unique("page"), Name: "Shop A", TokenStatus: domain.TokenStatusActive, IsActive: true})
	if err != nil {
		e.t.Fatal(err)
	}
	return ch
}

func (e *credEnv) duePost(ch *domain.Channel, change func(*domain.Post)) *domain.Post {
	e.t.Helper()
	draft := &domain.Post{ChannelID: ch.ID, Content: "hello", MediaType: domain.MediaTypeNone, Status: domain.PostStatusScheduled, ScheduledAt: time.Now().UTC().Add(-time.Minute), MaxRetries: 3}
	if change != nil {
		change(draft)
	}
	post, err := e.store.CreatePost(e.ctx, draft)
	if err != nil {
		e.t.Fatal(err)
	}
	return post
}

func (e *credEnv) read(id string) *domain.Post {
	e.t.Helper()
	post, err := e.store.GetPostByID(e.ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return post
}

// state is everything about a post that its runs may change.
func (e *credEnv) state(id string) string {
	p := e.read(id)
	next := "-"
	if p.NextRetryAt != nil {
		next = p.NextRetryAt.Format(time.RFC3339Nano)
	}
	_, _, waits := e.awaiting(id)
	return fmt.Sprintf("%s waits=%v handle=%q run=%s unknown=%v retries=%d next=%s code=%d %q ext=%q at=%s", p.Status, waits, p.EncryptedPublishHandle, p.PublishRun, p.OutcomeUnknown, p.RetryCount, next, p.LastErrorCode, p.LastErrorMessage, p.ExternalPostID, p.ScheduledAt.Format(time.RFC3339Nano))
}

type runOperation struct {
	name string
	from []string // the statuses it starts from
	call func(ctx context.Context, s database.Store, id, run string) error
}

var runOperations = []runOperation{
	{"QueuePost", []string{domain.PostStatusScheduled, domain.PostStatusFailed}, func(ctx context.Context, s database.Store, id, run string) error {
		_, err := s.QueuePost(ctx, id, run, time.Now())
		return err
	}},
	{"StartPost", []string{domain.PostStatusQueued}, func(ctx context.Context, s database.Store, id, run string) error {
		_, err := s.StartPost(ctx, id, run, "next")
		return err
	}},
	{"RenewRun", []string{domain.PostStatusProcessing}, func(ctx context.Context, s database.Store, id, run string) error { return s.RenewRun(ctx, id, run) }},
	{"SavePublishHandle", []string{domain.PostStatusProcessing, domain.PostStatusAwaitingPlatform}, func(ctx context.Context, s database.Store, id, run string) error {
		return s.SavePublishHandle(ctx, id, run, "sealed again")
	}},
	{"DropPublishHandle", []string{domain.PostStatusProcessing}, func(ctx context.Context, s database.Store, id, run string) error {
		return s.DropPublishHandle(ctx, id, run)
	}},
	{"MarkPostAwaiting", []string{domain.PostStatusProcessing, domain.PostStatusAwaitingPlatform}, func(ctx context.Context, s database.Store, id, run string) error {
		return s.MarkPostAwaiting(ctx, id, run, time.Minute)
	}},
	{"PlanPoll", []string{domain.PostStatusAwaitingPlatform}, func(ctx context.Context, s database.Store, id, run string) error {
		return s.PlanPoll(ctx, id, run, time.Minute)
	}},
	{"MarkPostHandedOver", []string{domain.PostStatusAwaitingPlatform}, func(ctx context.Context, s database.Store, id, run string) error {
		return s.MarkPostHandedOver(ctx, id, run)
	}},
	{"CancelAwaitingPost", []string{domain.PostStatusAwaitingPlatform}, func(ctx context.Context, s database.Store, id, run string) error {
		return s.CancelAwaitingPost(ctx, id, run)
	}},
	{"MarkPostFailedOrRetry", []string{domain.PostStatusQueued, domain.PostStatusProcessing, domain.PostStatusAwaitingPlatform}, func(ctx context.Context, s database.Store, id, run string) error {
		return s.MarkPostFailedOrRetry(ctx, id, run, domain.RunFailure{NewRun: "next", RetryCount: 1, Message: "m"})
	}},
}

// Every operation works from its own statuses with the right run id, and changes nothing in every other case.
func TestRunOperationsNeedTheirRun(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		foreign, _ := e.workspace()
		page := e.page()
		for _, op := range runOperations {
			for _, status := range postStatuses {
				post := e.duePost(page, nil)
				e.force(post.ID, status, "mine", false)
				e.hold(post.ID, "sealed")
				before := e.state(post.ID)
				for name, call := range map[string]func() error{
					"another run":       func() error { return op.call(e.ctx, e.store, post.ID, "other") },
					"an empty run":      func() error { return op.call(e.ctx, e.store, post.ID, "") },
					"another workspace": func() error { return op.call(foreign, e.store, post.ID, "mine") },
					"no workspace":      func() error { return op.call(t.Context(), e.store, post.ID, "mine") },
				} {
					if err := call(); err == nil {
						t.Errorf("%s from %s with %s succeeded", op.name, status, name)
					}
				}
				if got := e.state(post.ID); got != before {
					t.Errorf("%s from %s changed the post although it was refused\n got %s\nwant %s", op.name, status, got, before)
				}
				err := op.call(e.ctx, e.store, post.ID, "mine")
				if allowed := slices.Contains(op.from, status); allowed != (err == nil) {
					t.Errorf("%s from %s: %v", op.name, status, err)
				} else if !allowed {
					if !errors.Is(err, domain.ErrRunConflict) {
						t.Errorf("%s from %s: %v, want ErrRunConflict", op.name, status, err)
					}
					if got := e.state(post.ID); got != before {
						t.Errorf("%s from %s changed the post although it was refused\n got %s\nwant %s", op.name, status, got, before)
					}
				}
			}
			want := domain.ErrRunConflict
			if slices.Contains([]string{"QueuePost", "StartPost", "MarkPostAwaiting", "MarkPostFailedOrRetry"}, op.name) {
				want = domain.ErrPostNotFound // the worker tells a deleted post from one that has moved on
			}
			if err := op.call(e.ctx, e.store, "11111111-1111-4111-8111-111111111111", "mine"); !errors.Is(err, want) {
				t.Errorf("%s of a post that does not exist: %v, want %v", op.name, err, want)
			}
		}
	})
}

// A repeated write is "done", not a conflict: its first answer may have been lost.
func TestRunWritesCanBeRepeated(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		post := e.duePost(e.page(), nil)
		at := time.Now().UTC().Truncate(time.Second)
		queued, err := e.store.QueuePost(e.ctx, post.ID, post.PublishRun, at)
		if err != nil || queued.Status != domain.PostStatusQueued || queued.PublishRun == "" || !queued.ScheduledAt.Equal(at) {
			t.Fatalf("queued %+v, %v", queued, err)
		}
		for range 2 {
			started, err := e.store.StartPost(e.ctx, post.ID, queued.PublishRun, "run-1")
			if err != nil || started.Status != domain.PostStatusProcessing || started.PublishRun != "run-1" || started.Content != "hello" {
				t.Fatalf("started %+v, %v", started, err)
			}
		}
		next := time.Now().UTC().Add(time.Minute).Truncate(time.Second)
		for range 2 {
			if err := e.store.MarkPostFailedOrRetry(e.ctx, post.ID, "run-1", domain.RunFailure{NewRun: "end-1", RetryCount: 1, NextRetryAt: &next, Code: 2, Message: "later"}); err != nil {
				t.Fatal(err)
			}
		}
		if p := e.read(post.ID); p.Status != domain.PostStatusFailed || p.PublishRun != "end-1" || p.RetryCount != 1 || p.LastErrorCode != 2 || p.LastErrorMessage != "later" || !p.NextRetryAt.Equal(next) {
			t.Fatalf("ended as %s", e.state(post.ID))
		}
		if _, err := e.store.StartPost(e.ctx, post.ID, queued.PublishRun, "run-2"); !errors.Is(err, domain.ErrRunConflict) {
			t.Fatalf("a run id was started twice: %v", err)
		}
	})
}

// A run that starts another publication gives the open one up. Because that may still come out, the post stays in doubt
// until it is published.
func TestDropPublishHandle(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		post := e.duePost(e.page(), nil)
		at := time.Now().UTC().Truncate(time.Second)
		e.force(post.ID, domain.PostStatusProcessing, "asks", false)
		e.hold(post.ID, "sealed")
		if err := e.store.MarkPostFailedOrRetry(e.ctx, post.ID, "asks", domain.RunFailure{NewRun: "ended", RetryCount: 1, Code: 7, Message: domain.NotConfirmedMessage}); err != nil {
			t.Fatal(err)
		}
		queued, err := e.store.QueuePost(e.ctx, post.ID, "ended", at)
		if err != nil || queued.PublicationState() != domain.PublicationNotConfirmed {
			t.Fatalf("queued %+v, %v", queued, err)
		}
		if started, err := e.store.StartPost(e.ctx, post.ID, queued.PublishRun, "run"); err != nil || !started.MayGiveUp() {
			t.Fatalf("started %+v, %v", started, err)
		}
		for range 2 { // a repeated statement changes nothing more
			if err := e.store.DropPublishHandle(e.ctx, post.ID, "run"); err != nil {
				t.Fatal(err)
			}
		}
		if got := e.read(post.ID); got.HasPublishHandle() || !got.OutcomeUnknown || got.Status != domain.PostStatusProcessing || got.PublishRun != "run" || got.LastErrorCode != 0 || got.LastErrorMessage != "" || got.RetryCount != 1 {
			t.Fatalf("given up: %s", e.state(post.ID))
		}
		if err := e.store.MarkPostFailedOrRetry(e.ctx, post.ID, "run", domain.RunFailure{NewRun: "refused", RetryCount: 1, Message: "refused"}); err != nil {
			t.Fatal(err)
		}
		if got := e.read(post.ID); !got.Unconfirmed() || got.HasPublishHandle() || got.MayGiveUp() {
			t.Fatalf("after a refusal: %s", e.state(post.ID))
		}
		if _, err := e.store.MarkPostPublished(e.ctx, post.ID, domain.Publication{Run: "refused", NewRun: "out", ExternalPostID: "v2", PublishedAt: at}); err != nil {
			t.Fatal(err)
		}
		if got := e.read(post.ID); got.Status != domain.PostStatusPublished || got.Unconfirmed() {
			t.Fatalf("after it was published: %s", e.state(post.ID))
		}
	})
}

// Posts that wait for their platform are planned, not failed.
func TestStatsOfWaitingPosts(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		page, next := e.page(), time.Now().UTC().Add(time.Hour)
		for _, end := range []domain.RunFailure{
			{NextRetryAt: &next, Code: domain.ErrorCodeLimited}, // waits
			{NextRetryAt: &next, Code: 2},                       // tried again after an error
			{Code: domain.ErrorCodeLimited},                     // waited for too long
		} {
			post := e.duePost(page, nil)
			e.force(post.ID, domain.PostStatusProcessing, "run", false)
			if err := e.store.MarkPostFailedOrRetry(e.ctx, post.ID, "run", end); err != nil {
				t.Fatal(err)
			}
			if got, want := e.read(post.ID).WaitingUntil() != nil, end.NextRetryAt != nil && end.Code == domain.ErrorCodeLimited; got != want {
				t.Fatalf("%+v: waits %t, want %t", end, got, want)
			}
		}
		e.duePost(page, nil)
		stats, err := e.store.GetSystemStats(e.ctx)
		if err != nil || stats.ScheduledPosts != 2 || stats.FailedPosts != 2 || stats.QueuedPosts != 0 {
			t.Fatalf("%+v, %v", stats, err)
		}
	})
}

// The writes of a publication that stays open: repeated, and refused without a handle.
func TestWritesOfAnOpenPublication(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		post := e.duePost(e.page(), nil)
		later := time.Now().UTC().Add(time.Hour)
		e.force(post.ID, domain.PostStatusProcessing, "before", false)
		if err := e.store.MarkPostFailedOrRetry(e.ctx, post.ID, "before", domain.RunFailure{NewRun: "ended", RetryCount: 1, NextRetryAt: &later, Code: 7, Message: "refused (7)"}); err != nil {
			t.Fatal(err)
		}
		e.force(post.ID, domain.PostStatusProcessing, "run", false)
		if err := e.store.MarkPostAwaiting(e.ctx, post.ID, "run", time.Minute); !errors.Is(err, domain.ErrRunConflict) {
			t.Fatalf("waits without a handle: %v", err)
		}
		if err := e.store.SavePublishHandle(e.ctx, post.ID, "run", ""); !errors.Is(err, domain.ErrRunConflict) {
			t.Fatalf("saved an empty handle: %v", err)
		}
		for _, sealed := range []string{"one", "two", "two"} {
			if err := e.store.SavePublishHandle(e.ctx, post.ID, "run", sealed); err != nil {
				t.Fatal(err)
			}
			if p := e.read(post.ID); p.EncryptedPublishHandle != sealed || p.LastErrorCode != 0 || p.LastErrorMessage != "" || p.RetryCount != 1 { // how the earlier run ended is over
				t.Fatalf("%s", e.state(post.ID))
			}
		}
		if err := e.store.MarkPostAwaiting(e.ctx, post.ID, "run", time.Minute); err != nil {
			t.Fatal(err)
		}
		if p := e.read(post.ID); p.Status != domain.PostStatusAwaitingPlatform || p.NextRetryAt != nil || p.PublishRun != "run" || p.RetryCount != 1 || p.EncryptedPublishHandle != "two" {
			t.Fatalf("%s", e.state(post.ID))
		}
		e.age(10 * time.Second)
		if err := e.store.MarkPostAwaiting(e.ctx, post.ID, "run", time.Hour); err != nil { // its first answer was lost
			t.Fatal(err)
		}
		if waited, next, ok := e.awaiting(post.ID); !ok || (waited-10*time.Second).Abs() > 3*time.Second || (next-50*time.Second).Abs() > 3*time.Second {
			t.Fatalf("the repeated write moved the times: waited %s, next %s", waited, next)
		}
		if a, err := e.store.ClaimPoll(e.ctx, time.Minute); err != nil || a != nil {
			t.Fatalf("claimed before it was due: %+v %v", a, err)
		}
		for range 2 {
			if err := e.store.PlanPoll(e.ctx, post.ID, "run", 2*time.Hour); err != nil {
				t.Fatal(err)
			}
		}
		if _, next, _ := e.awaiting(post.ID); (next - 2*time.Hour).Abs() > 3*time.Second {
			t.Fatalf("next question in %s", next)
		}
		retry := time.Now().UTC().Add(time.Minute).Truncate(time.Second)
		for range 2 { // the platform gave up: the handle goes in the same write
			if err := e.store.MarkPostFailedOrRetry(e.ctx, post.ID, "run", domain.RunFailure{NewRun: "end", RetryCount: 2, NextRetryAt: &retry, Message: "dead", DropHandle: true}); err != nil {
				t.Fatal(err)
			}
		}
		if p := e.read(post.ID); p.Status != domain.PostStatusFailed || p.HasPublishHandle() || p.PublishRun != "end" || p.Unconfirmed() || p.RetryCount != 2 {
			t.Fatalf("%s", e.state(post.ID))
		}
		if _, _, waits := e.awaiting(post.ID); waits {
			t.Fatal("a failed post still waits")
		}
	})
}

// Everything that reads a status, for a post the platform is working on and for one that failed with an open publication.
func TestStoreConsumersOfOpenPublications(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		page := e.page()
		item, err := e.store.CreateLibraryItem(e.ctx, &domain.LibraryItem{ChannelID: page.ID, Content: "x", MediaType: domain.MediaTypeNone})
		if err != nil {
			t.Fatal(err)
		}
		waiting := e.duePost(page, func(p *domain.Post) { p.LibraryItemID = item.ID })
		e.force(waiting.ID, domain.PostStatusAwaitingPlatform, "run", false)
		open := func(status string) *domain.Post {
			p := e.duePost(page, nil)
			e.force(p.ID, status, "run", false)
			e.hold(p.ID, "sealed")
			return p
		}
		e.hold(waiting.ID, "sealed")
		failed, queued := open(domain.PostStatusFailed), open(domain.PostStatusQueued)
		text, reviewer := "new", domain.TenantFromContext(e.ctx).UserID

		before := e.state(waiting.ID)
		if stats, err := e.store.GetSystemStats(e.ctx); err != nil || stats.QueuedPosts != 2 {
			t.Errorf("stats %+v %v, want 2 queued posts", stats, err)
		}
		if list, err := e.store.QueryLibraryItems(e.ctx, domain.LibraryQuery{Unscheduled: true, Limit: 10}); err != nil || len(list) != 0 {
			t.Errorf("the library offers an item whose post is on its way: %+v %v", list, err)
		}
		if claimed, err := e.store.ClaimDuePosts(e.ctx, time.Now().UTC(), 10); err != nil || len(claimed) != 0 {
			t.Errorf("claimed %+v %v", claimed, err)
		}
		for name, call := range map[string]func(id string) error{
			"cancel":     func(id string) error { return e.store.CancelPost(e.ctx, id) },
			"unschedule": func(id string) error { return e.store.UnschedulePost(e.ctx, id) },
			"edit": func(id string) error {
				_, err := e.store.UpdatePost(e.ctx, id, domain.PostPatch{Content: &text})
				return err
			},
			"review": func(id string) error {
				_, err := e.store.ReviewPost(e.ctx, id, reviewer, domain.ApprovalActionApproved, "")
				return err
			},
		} {
			if err := call(waiting.ID); err == nil || e.state(waiting.ID) != before {
				t.Errorf("%s of a waiting post: %v\n got %s\nwant %s", name, err, e.state(waiting.ID), before)
			}
			if name == "cancel" {
				continue
			}
			for _, p := range []*domain.Post{failed, queued} {
				if err := call(p.ID); err == nil || !e.read(p.ID).HasPublishHandle() {
					t.Errorf("%s of a post with an open publication: %v, %s", name, err, e.state(p.ID))
				}
			}
		}
		for _, p := range []*domain.Post{failed, queued} {
			if err := e.store.CancelPost(e.ctx, p.ID); err != nil || e.read(p.ID).HasPublishHandle() || e.read(p.ID).Status != domain.PostStatusCancelled {
				t.Errorf("cancel: %v, %s", err, e.state(p.ID))
			}
		}
	})
}

// outcome_unknown stays until the post is PUBLISHED, whatever later runs say.
func TestOutcomeUnknownStays(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		post := e.duePost(e.page(), nil)
		e.force(post.ID, domain.PostStatusProcessing, "a", false)
		if err := e.store.MarkPostFailedOrRetry(e.ctx, post.ID, "a", domain.RunFailure{NewRun: "b", RetryCount: 1, OutcomeUnknown: true}); err != nil {
			t.Fatal(err)
		}
		queued, err := e.store.QueuePost(e.ctx, post.ID, "b", time.Now())
		if err != nil || !queued.Unconfirmed() {
			t.Fatalf("%+v %v", queued, err)
		}
		if _, err := e.store.StartPost(e.ctx, post.ID, queued.PublishRun, "c"); err != nil {
			t.Fatal(err)
		}
		if err := e.store.MarkPostFailedOrRetry(e.ctx, post.ID, "c", domain.RunFailure{NewRun: "d", RetryCount: 2, Message: "refused"}); err != nil {
			t.Fatal(err)
		}
		if p := e.read(post.ID); !p.Unconfirmed() || !p.OutcomeUnknown {
			t.Fatalf("a clear failure cleared it: %s", e.state(post.ID))
		}
		text := "new"
		if _, err := e.store.UpdatePost(e.ctx, post.ID, domain.PostPatch{Content: &text}); !errors.Is(err, domain.ErrPostNotEditable) {
			t.Fatalf("edited an unconfirmed post: %v", err)
		}
		if err := e.store.UnschedulePost(e.ctx, post.ID); err == nil {
			t.Fatal("an unconfirmed post became a draft")
		}
		if err := publishAs(e, post.ID, "ext"); err != nil {
			t.Fatal(err)
		}
		if p := e.read(post.ID); p.OutcomeUnknown || p.Unconfirmed() || p.LastErrorMessage != "" {
			t.Fatalf("still unknown after publishing: %s", e.state(post.ID))
		}
	})
}

func publishAs(e *credEnv, id, external string) error {
	_, err := e.store.MarkPostPublished(e.ctx, id, domain.Publication{ExternalPostID: external, PublishedAt: time.Now().UTC()})
	return err
}

// PUBLISHED wins from every status. Only the run that still holds the post is told so, and nothing is counted twice.
func TestPublishedWins(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		foreign, _ := e.workspace()
		page := e.page()
		for _, status := range postStatuses {
			item, err := e.store.CreateLibraryItem(e.ctx, &domain.LibraryItem{ChannelID: page.ID, Content: status, MediaType: domain.MediaTypeNone})
			if err != nil {
				t.Fatal(err)
			}
			post := e.duePost(page, func(p *domain.Post) { p.LibraryItemID, p.DeleteAfterPublish = item.ID, true })
			e.force(post.ID, status, "mine", true)
			mine := domain.Publication{Run: "mine", NewRun: "end", ExternalPostID: "ext-1", PublishedAt: time.Now().UTC()}
			for name, ctx := range map[string]context.Context{"another workspace": foreign, "no workspace": t.Context()} {
				if _, err := e.store.MarkPostPublished(ctx, post.ID, mine); err == nil {
					t.Fatalf("published by %s", name)
				}
			}
			rec, err := e.store.MarkPostPublished(e.ctx, post.ID, mine)
			if status == domain.PostStatusPublished {
				if err != nil || rec != (domain.PublishRecord{}) {
					t.Fatalf("second publication: %+v %v", rec, err)
				}
				continue
			}
			if want := (domain.PublishRecord{Changed: true, Held: status == domain.PostStatusProcessing || status == domain.PostStatusAwaitingPlatform, ExternalPostID: "ext-1"}); err != nil || rec != want {
				t.Fatalf("%s: %+v %v, want %+v", status, rec, err, want)
			}
			// The same writer again (its answer was lost), then another run with another id.
			if rec, err = e.store.MarkPostPublished(e.ctx, post.ID, mine); err != nil || !rec.Changed || !rec.Repeated || !rec.Held {
				t.Fatalf("%s: repeated write: %+v %v", status, rec, err)
			}
			rec, err = e.store.MarkPostPublished(e.ctx, post.ID, domain.Publication{Run: "mine", NewRun: "late", ExternalPostID: "ext-2", PublishedAt: time.Now().UTC()})
			if want := (domain.PublishRecord{ExternalPostID: "ext-1"}); err != nil || rec != want {
				t.Fatalf("%s: second id: %+v %v, want %+v", status, rec, err, want)
			}
			if p := e.read(post.ID); p.Status != domain.PostStatusPublished || p.ExternalPostID != "ext-1" || p.PublishRun != "end" || p.OutcomeUnknown {
				t.Fatalf("%s: %s", status, e.state(post.ID))
			}
			if got, err := e.store.GetLibraryItem(e.ctx, item.ID); err != nil || got.PublishCount != 1 || !got.Archived() {
				t.Fatalf("%s: library item %+v %v, want one publication", status, got, err)
			}
		}
	})
}

// A post that is tried again stands in line since its new time, not since the first one: posts that wait for their
// platform would come before all others for hours.
func TestDuePostsStandInLineSinceTheyAreDue(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		page, now := e.page(), time.Now().UTC()
		due := func(ago time.Duration) *domain.Post {
			return e.duePost(page, func(p *domain.Post) { p.ScheduledAt = now.Add(-ago) })
		}
		again := func(first, ago time.Duration) *domain.Post {
			p, next := due(first), now.Add(-ago)
			e.force(p.ID, domain.PostStatusFailed, "run", false)
			e.planned(p.ID, 0, &next)
			return p
		}
		want := []string{again(5*time.Hour, 40*time.Minute).ID, due(30 * time.Minute).ID}
		for hours := range 6 { // all waited for the same moment; the one planned first was made last
			want = slices.Insert(want, 2, again(time.Duration(9+hours)*time.Hour, 20*time.Minute).ID)
		}
		want = append(want, due(10*time.Minute).ID)
		again(9*time.Hour, -time.Minute) // not yet
		for i, id := range want {
			claimed, err := e.store.ClaimDuePosts(e.ctx, now, 1)
			if err != nil || len(claimed) != 1 || claimed[0].ID != id {
				t.Fatalf("claim %d: %+v %v, want %s of %v", i+1, claimed, err, id, want)
			}
		}
		if claimed, err := e.store.ClaimDuePosts(e.ctx, now, 1); err != nil || len(claimed) != 0 {
			t.Fatalf("claimed %+v %v", claimed, err)
		}

		// One scan takes many, and hands them out in the same order.
		want, pages := make([]string, 40), []*domain.Channel{page, e.page(), e.page()}
		for _, i := range rand.Perm(len(want)) {
			page = pages[i%len(pages)]
			want[i] = again(24*time.Hour-time.Duration(i)*time.Minute, time.Minute).ID
		}
		store := e.store
		if e.postgres != nil { // the plan of a small table: its UPDATE returns the posts in the order it finds them
			e.postgres.SetMaxOpenConns(1)
			e.exec("SET enable_nestloop = off")
			e.exec("SET enable_mergejoin = off")
			store = database.NewPostgresStore(e.postgres)
		}
		claimed, err := store.ClaimDuePosts(e.ctx, now, 50)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, p := range claimed {
			got = append(got, p.ID)
			if p.OrganizationID != e.org || p.ChannelID != e.read(p.ID).ChannelID || p.QueueTier == "" || p.Status != domain.PostStatusQueued || e.read(p.ID).PublishRun != p.PublishRun {
				t.Fatalf("claimed %+v", p)
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("one scan hands out\n%v, want\n%v", got, want)
		}
	})
}

// Every way into QUEUED makes a new run; every edit does too, so no older job fits the post again.
func TestQueuedPostsGetANewRun(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		page := e.page()
		created := e.duePost(page, func(p *domain.Post) { p.Status = domain.PostStatusQueued })
		if created.PublishRun == "" || e.read(created.ID).PublishRun != created.PublishRun {
			t.Fatalf("created without a run: %q", created.PublishRun)
		}
		due, other := e.duePost(page, nil), e.duePost(page, nil)
		claimed, err := e.store.ClaimDuePosts(e.ctx, time.Now().UTC(), 10)
		if err != nil || len(claimed) != 2 || claimed[0].PublishRun == "" || claimed[0].PublishRun == claimed[1].PublishRun {
			t.Fatalf("claimed %+v %v", claimed, err)
		}
		for _, p := range claimed {
			if stored := e.read(p.ID); stored.PublishRun != p.PublishRun || (p.ID != due.ID && p.ID != other.ID) || !p.Job(time.Now()).Fits(stored) {
				t.Fatalf("claimed %+v, stored %s", p, e.state(p.ID))
			}
		}
		pending := e.duePost(page, func(p *domain.Post) { p.Status = domain.PostStatusPendingApproval })
		reviewer := domain.TenantFromContext(e.ctx).UserID
		approved, err := e.store.ReviewPost(e.ctx, pending.ID, reviewer, domain.ApprovalActionApproved, "")
		if err != nil || approved.Status != domain.PostStatusQueued || approved.PublishRun == "" {
			t.Fatalf("approved %+v %v", approved, err)
		}
		editable := e.duePost(page, nil)
		text, seen := "edited", map[string]bool{"": true}
		for range 2 {
			updated, err := e.store.UpdatePost(e.ctx, editable.ID, domain.PostPatch{Content: &text})
			if err != nil || seen[updated.PublishRun] {
				t.Fatalf("edited without a new run: %+v %v", updated, err)
			}
			seen[updated.PublishRun] = true
		}
	})
}

// Jobs from before the deploy carry no run id.
func TestOldJobsFitOnlyOldPosts(t *testing.T) {
	post := domain.Post{Status: domain.PostStatusQueued, RetryCount: 1}
	for name, tc := range map[string]struct {
		job    domain.PublishJobPayload
		change func(*domain.Post)
		want   bool
	}{
		"its own attempt":             {domain.PublishJobPayload{Attempt: 2}, nil, true},
		"an earlier attempt":          {domain.PublishJobPayload{Attempt: 1}, nil, false},
		"a post queued since":         {domain.PublishJobPayload{Attempt: 2}, func(p *domain.Post) { p.PublishRun = "r" }, false},
		"a post that is not queued":   {domain.PublishJobPayload{Attempt: 2}, func(p *domain.Post) { p.Status = domain.PostStatusProcessing }, false},
		"a new job for its post":      {domain.PublishJobPayload{Attempt: 9, RunID: "r"}, func(p *domain.Post) { p.PublishRun = "r" }, true},
		"a new job for a later queue": {domain.PublishJobPayload{Attempt: 2, RunID: "r"}, func(p *domain.Post) { p.PublishRun = "s" }, false},
		"a new job for an old post":   {domain.PublishJobPayload{Attempt: 2, RunID: "r"}, nil, false},
	} {
		p := post
		if tc.change != nil {
			tc.change(&p)
		}
		if got := tc.job.Fits(&p); got != tc.want {
			t.Errorf("%s: fits = %v", name, got)
		}
	}
}

var ages = domain.RecoveryAges{Running: 5 * time.Minute, Queued: 10 * time.Minute, TooLate: 24 * time.Hour}

func (e *credEnv) recover() map[string]domain.RecoveredPost {
	e.t.Helper()
	list, err := e.store.RecoverRuns(e.ctx, ages)
	if err != nil {
		e.t.Fatal(err)
	}
	byID := map[string]domain.RecoveredPost{}
	for _, r := range list {
		byID[r.Post.ID] = r
	}
	return byID
}

func TestRecoverRuns(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		page := e.page()
		in := func(status string, unknown bool, change func(*domain.Post)) *domain.Post {
			p := e.duePost(page, change)
			e.force(p.ID, status, "run", unknown)
			return p
		}
		retried := time.Now().UTC().Add(-23 * time.Hour)
		late := func(p *domain.Post) { p.ScheduledAt = time.Now().UTC().Add(-25 * time.Hour) }
		running, queued := in(domain.PostStatusProcessing, false, nil), in(domain.PostStatusQueued, false, nil)
		e.planned(running.ID, 1, nil)
		tooLate, unsure := in(domain.PostStatusQueued, false, late), in(domain.PostStatusQueued, true, late)
		justRetried := in(domain.PostStatusQueued, false, late)
		e.planned(justRetried.ID, 0, &retried)
		var untouched []*domain.Post
		for _, status := range postStatuses {
			if status != domain.PostStatusProcessing && status != domain.PostStatusQueued {
				untouched = append(untouched, in(status, false, late))
			}
		}
		if got := e.recover(); len(got) != 0 {
			t.Fatalf("recovered posts that are alive: %+v", got)
		}
		e.age(5*time.Minute + time.Second)
		if err := e.store.RenewRun(e.ctx, running.ID, "run"); err != nil {
			t.Fatal(err)
		}
		if got := e.recover(); len(got) != 0 {
			t.Fatalf("recovered a run with a sign of life or a post queued for 5 min: %+v", got)
		}
		e.age(5*time.Minute + time.Second)
		before := map[string]string{}
		for _, p := range untouched {
			before[p.ID] = e.state(p.ID)
		}

		got := e.recover()
		if len(got) != 5 {
			t.Fatalf("recovered %d posts, want 5: %+v", len(got), got)
		}
		for name, want := range map[string]struct {
			post    *domain.Post
			action  domain.RecoveryAction
			retries int
			message string
			unknown bool
		}{
			"cut run":           {running, domain.RecoveredCut, 2, domain.RecoveredCutMessage, true},
			"lost job":          {queued, domain.RecoveredQueued, 0, "", false},
			"retried yesterday": {justRetried, domain.RecoveredQueued, 0, "", false},
			"too late":          {tooLate, domain.RecoveredLate, 0, domain.RecoveredLateMessage, false},
			"too late, unknown": {unsure, domain.RecoveredLate, 0, domain.RecoveredLateUnknownMessage, true},
		} {
			r, p := got[want.post.ID], e.read(want.post.ID)
			if r.Action != want.action || r.Post.PublishRun != p.PublishRun || r.Post.Status != p.Status || r.Post.OutcomeUnknown != p.OutcomeUnknown || r.Post.RetryCount != p.RetryCount ||
				r.Post.OrganizationID != e.org || r.Post.ChannelID != page.ID || r.Post.QueueTier != p.QueueTier || r.Post.MaxRetries != 3 {
				t.Errorf("%s: %+v, stored %s", name, r, e.state(p.ID))
			}
			ended := want.action != domain.RecoveredQueued
			if ended != (p.Status == domain.PostStatusFailed) || ended == (p.PublishRun == "run") || p.PublishRun == "" ||
				p.RetryCount != want.retries || p.LastErrorMessage != want.message || p.OutcomeUnknown != want.unknown || (ended && p.NextRetryAt != nil) {
				t.Errorf("%s: %s", name, e.state(p.ID))
			}
		}
		for _, p := range untouched {
			if got := e.state(p.ID); got != before[p.ID] {
				t.Errorf("recovery changed a post in flight nowhere: %s", got)
			}
		}
		if got := e.recover(); len(got) != 0 {
			t.Fatalf("recovered twice: %+v", got)
		}
		if _, err := e.store.RecoverRuns(t.Context(), ages); err == nil {
			t.Fatal("recovery without a workspace")
		}
	})
}

// A run that was cut while it asked about a publication for a person leaves the post as it was: whether another one is
// started is still for them to decide.
func TestRecoverACutQuestion(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		page := e.page()
		for message, asked := range map[string]bool{
			domain.NotConfirmedMessage:                  true,
			domain.NotConfirmedBecause("refused (403)"): true,
			domain.NotPostedMessage:                     true,
			"connection reset":                          false,
		} {
			post := e.duePost(page, nil)
			e.force(post.ID, domain.PostStatusProcessing, "before", false)
			e.hold(post.ID, "sealed")
			if err := e.store.MarkPostFailedOrRetry(e.ctx, post.ID, "before", domain.RunFailure{NewRun: "ended", RetryCount: 1, Code: 7, Message: message}); err != nil {
				t.Fatal(err)
			}
			queued, err := e.store.QueuePost(e.ctx, post.ID, "ended", time.Now().UTC())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := e.store.StartPost(e.ctx, post.ID, queued.PublishRun, "cut"); err != nil {
				t.Fatal(err)
			}
			e.age(6 * time.Minute)
			r, got := e.recover()[post.ID], e.read(post.ID)
			if r.Action != domain.RecoveredCut || r.Post.PublishRun != got.PublishRun || got.PublishRun == "cut" || got.Status != domain.PostStatusFailed ||
				got.EncryptedPublishHandle != "sealed" || got.OutcomeUnknown || got.LastErrorCode != 0 || (r.Post.NextRetryAt == nil) != asked || (got.NextRetryAt == nil) != asked || got.MayGiveUp() != asked {
				t.Errorf("%s: %+v, stored %s", message, r, e.state(post.ID))
			}
			if want := map[bool]int{true: 1, false: 2}[asked]; got.RetryCount != want || asked && got.LastErrorMessage != message {
				t.Errorf("%s: %s", message, e.state(post.ID))
			}
		}
	})
}

// Somebody may change a due post between the moment a claim sees it and the moment the claim locks it.
func TestPostgresClaimLeavesAPostThatWasJustCancelled(t *testing.T) {
	onPostgres(t, func(t *testing.T, e *credEnv) {
		page := e.page()
		for range 5 {
			posts := make([]*domain.Post, 200)
			for i := range posts {
				posts[i] = &domain.Post{ChannelID: page.ID, Content: "x", MediaType: domain.MediaTypeNone, Status: domain.PostStatusScheduled, ScheduledAt: time.Now().UTC().Add(-time.Minute)}
			}
			if _, err := e.store.CreatePostsBatch(e.ctx, nil, posts); err != nil {
				t.Fatal(err)
			}
			var claims sync.WaitGroup
			claims.Go(func() {
				for range 20 {
					if _, err := e.store.ClaimDuePosts(e.ctx, time.Now().UTC(), len(posts)); err != nil {
						t.Error(err)
					}
				}
			})
			for _, p := range posts {
				if err := e.store.CancelPost(e.ctx, p.ID); err != nil {
					t.Error(err)
				}
			}
			claims.Wait()
			for _, p := range posts {
				if got := e.read(p.ID); got.Status != domain.PostStatusCancelled {
					t.Fatalf("a cancelled post became %s", e.state(p.ID))
				}
			}
		}
	})
}

// A post that could not be created completely does not exist: recovery would publish it.
func TestPostgresPostIsCreatedWholeOrNotAtAll(t *testing.T) {
	onPostgres(t, func(t *testing.T, e *credEnv) {
		page := e.page()
		draft := func() *domain.Post {
			return &domain.Post{ChannelID: page.ID, Content: "hello", MediaType: domain.MediaTypeNone, Status: domain.PostStatusQueued, ScheduledAt: time.Now().UTC(), Comments: []domain.PostComment{{Content: "first"}}}
		}
		none := func(why string) {
			t.Helper()
			e.age(11 * time.Minute)
			if got := e.recover(); len(got) != 0 {
				t.Fatalf("%s: a post that was not created is sent: %+v", why, got)
			}
		}
		bad := draft()
		bad.Comments[0].Content = "\x00" // PostgreSQL refuses it
		if _, err := e.store.CreatePost(e.ctx, bad); err == nil {
			t.Fatal("the comment was stored")
		}
		none("a comment failed")
		for _, committed := range []bool{false, true} {
			db := sql.OpenDB(lossy{committed: committed})
			t.Cleanup(func() { db.Close() })
			store := database.NewPostgresStore(db)
			one, err := store.CreatePost(e.ctx, draft())
			if (err == nil) != committed {
				t.Fatalf("committed %v: %v", committed, err)
			}
			several, err := store.CreatePostsBatch(e.ctx, nil, []*domain.Post{draft(), draft()})
			if (err == nil) != committed {
				t.Fatalf("committed %v: %v", committed, err)
			}
			if !committed {
				none("the commit failed")
				continue
			}
			for _, p := range append(several, one) {
				if got := e.read(p.ID); got.Status != domain.PostStatusQueued || got.PublishRun != p.PublishRun {
					t.Fatalf("stored %s", e.state(p.ID))
				}
			}
		}
	})
}

// A post that is approved long after its time is due when it is approved.
func TestALateApprovalIsNotTooLate(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		reviewer, err := e.store.CreateUser(e.ctx, &domain.User{Email: unique("reviewer") + "@example.test", PasswordHash: "x", FullName: "Reviewer"})
		if err != nil {
			t.Fatal(err)
		}
		post := e.duePost(e.page(), func(p *domain.Post) {
			p.Status, p.ScheduledAt = domain.PostStatusPendingApproval, time.Now().UTC().Add(-25*time.Hour)
		})
		if approved, err := e.store.ReviewPost(e.ctx, post.ID, reviewer.ID, domain.ApprovalActionApproved, ""); err != nil || approved.Status != domain.PostStatusQueued {
			t.Fatalf("%+v %v", approved, err)
		}
		e.age(11 * time.Minute)
		if got := e.recover(); len(got) != 1 || got[post.ID].Action != domain.RecoveredQueued {
			t.Fatalf("recovered %+v, want the job pushed again", got)
		}
	})
}

// lossy opens connections whose commits are answered with an error: after the commit, or instead of it.
type lossy struct {
	committed bool
	gone      *atomic.Bool // set by a commit; from then on nothing is answered
	late      bool         // changes of posts are answered when their context has ended
	then      func()       // called when a commit has ended
}

type lossyConn struct {
	pgConnection
	lossy
}

type pgConnection interface {
	driver.Conn
	driver.Pinger
	driver.ExecerContext
	driver.QueryerContext
}

type lossyTx struct {
	driver.Tx
	lossy
}

func (l lossy) Driver() driver.Driver { return &pgdriver.Driver{} }

func (l lossy) Connect(context.Context) (driver.Conn, error) {
	conn, err := l.Driver().Open(os.Getenv("POSTPILOT_TEST_DATABASE_URL"))
	if err != nil {
		return nil, err
	}
	return lossyConn{conn.(pgConnection), l}, nil
}

func (c lossyConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if c.gone != nil && c.gone.Load() {
		return nil, io.ErrUnexpectedEOF
	}
	return c.pgConnection.QueryContext(ctx, query, args)
}

func (c lossyConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	res, err := c.pgConnection.ExecContext(ctx, query, args)
	if c.late && strings.HasPrefix(query, "UPDATE posts") {
		<-ctx.Done()
		time.Sleep(20 * time.Millisecond) // the context of the transaction is derived from this one, and ends after it
	}
	return res, err
}

func (c lossyConn) Begin() (driver.Tx, error) {
	tx, err := c.pgConnection.Begin()
	return lossyTx{tx, c.lossy}, err
}

func (t lossyTx) Commit() error {
	end := t.Tx.Rollback
	if t.committed {
		end = t.Tx.Commit
	}
	if t.gone != nil {
		defer t.gone.Store(true)
	}
	if t.then != nil {
		defer t.then()
	}
	return errors.Join(end(), io.ErrUnexpectedEOF)
}

// When the answer to its commit is lost, recovery reports what the database holds: a post that ended needs its alert.
func TestPostgresRecoveryWithoutAnAnswerToItsCommit(t *testing.T) {
	for name, committed := range map[string]bool{"committed": true, "not committed": false} {
		t.Run(name, func(t *testing.T) {
			onPostgres(t, func(t *testing.T, e *credEnv) {
				post := e.duePost(e.page(), nil)
				e.force(post.ID, domain.PostStatusProcessing, "run", false)
				e.age(6 * time.Minute)
				db := sql.OpenDB(lossy{committed: committed})
				t.Cleanup(func() { db.Close() })
				got, err := database.NewPostgresStore(db).RecoverRuns(e.ctx, ages)
				if err == nil || (len(got) == 1) != committed || (e.read(post.ID).Status == domain.PostStatusFailed) != committed {
					t.Fatalf("%+v %v, stored %s", got, err, e.state(post.ID))
				}
				if committed && (got[0].Post.ID != post.ID || got[0].Action != domain.RecoveredCut) {
					t.Fatalf("%+v", got)
				}
			})
		})
	}
}

// When nobody can say whether the post has ended, it counts as ended: an alert too many is better than none.
func TestPostgresRecoveryWithoutADatabaseAfterItsCommit(t *testing.T) {
	onPostgres(t, func(t *testing.T, e *credEnv) {
		post := e.duePost(e.page(), nil)
		e.force(post.ID, domain.PostStatusProcessing, "run", false)
		e.age(6 * time.Minute)
		db := sql.OpenDB(lossy{committed: true, gone: new(atomic.Bool)})
		t.Cleanup(func() { db.Close() })
		got, err := database.NewPostgresStore(db).RecoverRuns(e.ctx, ages)
		if err == nil || len(got) != 1 || got[0].Post.ID != post.ID || e.read(post.ID).Status != domain.PostStatusFailed {
			t.Fatalf("%+v %v, stored %s", got, err, e.state(post.ID))
		}
	})
}

// A post that is queued although the answer was lost is queued: its job has to be pushed.
func TestPostgresQueueingWithoutAnAnswerToItsCommit(t *testing.T) {
	onPostgres(t, func(t *testing.T, e *credEnv) {
		for _, committed := range []bool{true, false} {
			db := sql.OpenDB(lossy{committed: committed})
			t.Cleanup(func() { db.Close() })
			post := e.duePost(e.page(), nil)
			queued, err := database.NewPostgresStore(db).QueuePost(e.ctx, post.ID, post.PublishRun, time.Now().UTC())
			if (err == nil) != committed || (e.read(post.ID).Status == domain.PostStatusQueued) != committed {
				t.Fatalf("committed %v: %v, stored %s", committed, err, e.state(post.ID))
			}
			if committed && queued.PublishRun != e.read(post.ID).PublishRun {
				t.Fatalf("got run %q, stored %s", queued.PublishRun, e.state(post.ID))
			}
		}
	})
}

// An ending whose commit was never sent is not stored: recovery ends the post and tells about it.
func TestPostgresEndingThatIsNotCommittedInTime(t *testing.T) {
	onPostgres(t, func(t *testing.T, e *credEnv) {
		db := sql.OpenDB(lossy{late: true})
		t.Cleanup(func() { db.Close() })
		store, post := database.NewPostgresStore(db), e.duePost(e.page(), nil)
		e.force(post.ID, domain.PostStatusProcessing, "run", false)
		short := func() context.Context {
			ctx, cancel := context.WithTimeout(e.ctx, 200*time.Millisecond)
			t.Cleanup(cancel)
			return ctx
		}
		if err := store.MarkPostFailedOrRetry(short(), post.ID, "run", domain.RunFailure{NewRun: "next", RetryCount: 1, Message: "x"}); err == nil || errors.Is(err, domain.ErrMaybeStored) {
			t.Fatalf("failed: %v", err)
		}
		rec, err := store.MarkPostPublished(short(), post.ID, domain.Publication{Run: "run", NewRun: "next", ExternalPostID: "ext", PublishedAt: time.Now()})
		if err == nil || rec != (domain.PublishRecord{}) {
			t.Fatalf("published: %+v %v", rec, err)
		}
		if got := e.read(post.ID); got.Status != domain.PostStatusProcessing || got.PublishRun != "run" {
			t.Fatalf("stored %s", e.state(post.ID))
		}
	})
}

// The writer of an ending learns that it may be stored, because then nobody else tells the operators.
func TestPostgresEndingWithoutAnAnswerToItsCommit(t *testing.T) {
	for name, committed := range map[string]bool{"committed": true, "not committed": false} {
		t.Run(name, func(t *testing.T) {
			onPostgres(t, func(t *testing.T, e *credEnv) {
				db := sql.OpenDB(lossy{committed: committed})
				t.Cleanup(func() { db.Close() })
				store, page := database.NewPostgresStore(db), e.page()
				failed, published := e.duePost(page, nil), e.duePost(page, nil)
				for _, p := range []*domain.Post{failed, published} {
					e.force(p.ID, domain.PostStatusProcessing, "run", false)
				}
				if err := store.MarkPostFailedOrRetry(e.ctx, failed.ID, "run", domain.RunFailure{NewRun: "next", RetryCount: 1, Message: "x"}); !errors.Is(err, domain.ErrMaybeStored) {
					t.Fatalf("failed: %v", err)
				}
				rec, err := store.MarkPostPublished(e.ctx, published.ID, domain.Publication{Run: "run", NewRun: "next", ExternalPostID: "ext", PublishedAt: time.Now()})
				if err == nil || !rec.Changed {
					t.Fatalf("published: %+v %v", rec, err)
				}
				if got := e.read(failed.ID).Status == domain.PostStatusFailed; got != committed {
					t.Fatalf("set-up: stored %s", e.state(failed.ID))
				}
				if got := e.read(published.ID).Status == domain.PostStatusPublished; got != committed {
					t.Fatalf("set-up: stored %s", e.state(published.ID))
				}
			})
		})
	}
}

// Restoring a library item touches the posts that wait for it; that must not hide how late they are.
func TestLatenessSurvivesOtherWrites(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		page := e.page()
		item, err := e.store.CreateLibraryItem(e.ctx, &domain.LibraryItem{ChannelID: page.ID, Content: "x", MediaType: domain.MediaTypeNone})
		if err != nil {
			t.Fatal(err)
		}
		from := func(p *domain.Post) { p.LibraryItemID, p.DeleteAfterPublish = item.ID, true }
		post := e.duePost(page, from)
		e.force(post.ID, domain.PostStatusQueued, "run", false)
		e.age(25 * time.Hour)
		if err := publishAs(e, e.duePost(page, from).ID, "ext"); err != nil { // archives the item
			t.Fatal(err)
		}
		if _, err := e.store.RestoreLibraryItem(e.ctx, item.ID); err != nil {
			t.Fatal(err)
		}
		if got := e.recover(); len(got) != 0 {
			t.Fatalf("set-up: the item did not touch the waiting post: %+v", got)
		}
		e.age(11 * time.Minute)
		if got := e.recover()[post.ID]; got.Action != domain.RecoveredLate {
			t.Fatalf("got %+v, want it to end", got)
		}
	})
}

// Two workers recover at the same time: every post is taken by one of them.
func TestRecoveryByTwoWorkers(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		page := e.page()
		const posts = 20
		for i := range posts {
			e.force(e.duePost(page, nil).ID, []string{domain.PostStatusProcessing, domain.PostStatusQueued}[i%2], "run", false)
		}
		e.age(11 * time.Minute)
		var mu sync.Mutex
		var wg sync.WaitGroup
		taken := map[string]int{}
		for range 2 {
			store := e.open()
			wg.Go(func() {
				for range 3 {
					list, err := store.RecoverRuns(e.ctx, ages)
					if err != nil {
						t.Error(err)
					}
					mu.Lock()
					for _, r := range list {
						taken[r.Post.ID]++
					}
					mu.Unlock()
				}
			})
		}
		wg.Wait()
		if len(taken) != posts {
			t.Fatalf("%d of %d posts recovered", len(taken), posts)
		}
		for id, n := range taken {
			if n != 1 {
				t.Errorf("post %s recovered %d times", id, n)
			}
		}
	})
}

// Migration 000016 keeps every post, down and up again.
func TestPostgresPublishRunMigrationKeepsPosts(t *testing.T) {
	onPostgres(t, func(t *testing.T, e *credEnv) {
		page := e.page()
		for _, status := range postStatuses {
			e.force(e.duePost(page, func(p *domain.Post) { p.Content, p.RetryCount = status, 2 }).ID, status, "run", true)
		}
		rows := func(columns string) string {
			t.Helper()
			var got string
			if err := e.postgres.QueryRowContext(t.Context(), "SELECT string_agg(("+columns+")::text, E'\n' ORDER BY id) FROM posts p WHERE organization_id = $1", e.org).Scan(&got); err != nil {
				t.Fatal(err)
			}
			return got
		}
		const others = "to_jsonb(p) - 'publish_run' - 'outcome_unknown'"
		up, down := migration(t, "000016")
		t.Cleanup(func() { _, _ = e.postgres.Exec(up) })
		before := rows(others)
		if strings.Count(before, "\n") != len(postStatuses)-1 {
			t.Fatalf("set-up: %s", before)
		}
		for range 2 {
			e.exec(down)
			if got := rows("to_jsonb(p)"); got != before {
				t.Fatalf("down changed posts\n got %s\nwant %s", got, before)
			}
			e.exec(up)
			if got := rows(others); got != before {
				t.Fatalf("up changed posts\n got %s\nwant %s", got, before)
			}
			if got := rows("concat(publish_run, outcome_unknown::text)"); got != strings.TrimSuffix(strings.Repeat("false\n", len(postStatuses)), "\n") {
				t.Fatalf("new columns are %q", got)
			}
		}
	})
}

// Migration 000017 keeps every post, down and up again. The down ends the open publications first: without their handles
// nobody can ask the platforms, and the due scan must not send those posts again.
func TestPostgresAwaitingMigrationEndsOpenPublications(t *testing.T) {
	onPostgres(t, func(t *testing.T, e *credEnv) {
		page := e.page()
		past := time.Now().UTC().Add(-time.Minute)
		ended := map[string]bool{} // posts whose publication is open
		for _, status := range postStatuses {
			for _, handle := range []string{"", "sealed"} {
				p := e.duePost(page, func(p *domain.Post) { p.Content = status + handle })
				e.force(p.ID, status, "run-"+status, false)
				e.hold(p.ID, handle)
				if status == domain.PostStatusFailed {
					e.planned(p.ID, 1, &past)
				}
				final := status == domain.PostStatusPublished || status == domain.PostStatusCancelled
				ended[p.ID] = status == domain.PostStatusAwaitingPlatform || (handle != "" && !final)
			}
		}
		rows := func() map[string]string {
			t.Helper()
			got := map[string]string{}
			list, err := e.postgres.QueryContext(t.Context(), `SELECT id::text, (to_jsonb(p) - 'encrypted_publish_handle' - 'awaiting_since' - 'next_poll_at')::text
				FROM posts p WHERE organization_id = $1`, e.org)
			if err != nil {
				t.Fatal(err)
			}
			defer list.Close()
			for list.Next() {
				var id, row string
				if err := list.Scan(&id, &row); err != nil {
					t.Fatal(err)
				}
				got[id] = row
			}
			return got
		}
		up, down := migration(t, "000017")
		t.Cleanup(func() { _, _ = e.postgres.Exec(up) })
		before := rows()
		e.exec(down)
		e.exec(down) // again, as after a rollback that was cut
		after := rows()
		if len(before) != 2*len(postStatuses) || len(after) != len(before) {
			t.Fatalf("%d posts before, %d after", len(before), len(after))
		}
		for id, row := range after {
			if !ended[id] && row != before[id] {
				t.Errorf("down changed a post without an open publication\n got %s\nwant %s", row, before[id])
			}
		}
		e.exec(up)
		for id, row := range rows() {
			if row != after[id] {
				t.Errorf("up changed a post\n got %s\nwant %s", row, after[id])
			}
			p := e.read(id)
			if _, _, waits := e.awaiting(id); waits || p.HasPublishHandle() {
				t.Errorf("new columns are filled: %s", e.state(id))
			}
			if ended[id] && (p.Status != domain.PostStatusFailed || !p.OutcomeUnknown || p.NextRetryAt != nil || strings.HasPrefix(p.PublishRun, "run-") || len(p.PublishRun) != 36 ||
				p.LastErrorMessage != "outcome unknown: the platform can no longer be asked") {
				t.Errorf("an open publication became %s", e.state(id))
			}
		}
		claimed, err := e.store.ClaimDuePosts(e.ctx, time.Now().UTC(), 100)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range claimed {
			if ended[p.ID] {
				t.Errorf("the due scan sends a post again that may be public: %s", e.state(p.ID))
			}
		}
		if len(claimed) != 2 { // the SCHEDULED and the FAILED post without a handle
			t.Errorf("%d posts claimed, want 2", len(claimed))
		}
		e.exec(down) // on rows that are clean
		e.exec(up)
	})
}

func migration(t *testing.T, version string) (up, down string) {
	t.Helper()
	files, err := database.LoadEmbeddedMigrations()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if f.Version == version && f.UpSQL != "" && f.DownSQL != "" {
			return f.UpSQL, f.DownSQL
		}
	}
	t.Fatalf("migration %s not found", version)
	return "", ""
}
