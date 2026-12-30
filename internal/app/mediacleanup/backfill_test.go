package mediacleanup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/database"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

const mib = 1024 * 1024

func (f fixture) assetSized(t *testing.T, name string, size int64) *domain.MediaAsset {
	t.Helper()
	key := "uploads/20261230/" + uid() + "_" + name
	a, err := f.store.CreateMediaAsset(f.ctx, &domain.MediaAsset{FileName: name, StorageKey: key, PublicURL: bucket + "/" + key, MimeType: "image/png", FileSizeBytes: size})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func (f fixture) publishedWith(t *testing.T, assets ...*domain.MediaAsset) *domain.Post {
	t.Helper()
	var urls []string
	for _, a := range assets {
		urls = append(urls, a.PublicURL)
	}
	kind := domain.MediaTypeImage
	if len(urls) > 1 {
		kind = domain.MediaTypeAlbum
	}
	p := f.post(t, kind, urls...)
	f.publish(t, p)
	return p
}

func fetcherFor(assets ...*domain.MediaAsset) fakeFetcher {
	known := map[string]bool{}
	for _, a := range assets {
		known[a.PublicURL] = true
	}
	return fakeFetcher{known: known}
}

func noSleep(context.Context, time.Duration) {}

func TestBackfillDryRunDeletesNothingAndReportsEachPost(t *testing.T) {
	f := newFixture(t, database.NewInMemoryStore())
	a1, a2 := f.assetSized(t, "a.png", 1*mib), f.assetSized(t, "b.png", 2*mib)
	album := f.publishedWith(t, a1, a2)
	a3 := f.assetSized(t, "c.png", mib/2)
	single := f.publishedWith(t, a3)
	held := f.assetSized(t, "held.png", 4*mib)
	heldPost := f.publishedWith(t, held)
	f.post(t, domain.MediaTypeImage, held.PublicURL) // a scheduled post still uses it

	objects := &fakeObjects{}
	var out bytes.Buffer
	code := Backfill(f.ctx, f.store, New(f.store, objects, fetcherFor(a1, a2, a3, held), "", quiet()),
		BackfillOptions{Apply: false, Enabled: true, Workers: 5, Pause: time.Second, Out: &out, Sleep: noSleep})
	if code != ExitOK {
		t.Fatalf("exit = %d, want 0\n%s", code, out.String())
	}
	if got := objects.deletedKeys(); len(got) != 0 || len(objects.puts) != 0 {
		t.Fatalf("dry-run touched storage: deleted %v, wrote %v", got, keys(objects.puts))
	}
	for _, a := range []*domain.MediaAsset{a1, a2, a3, held} {
		if !f.assetExists(t, a.ID) {
			t.Fatalf("dry-run deleted media asset %s", a.FileName)
		}
	}
	if got := f.reload(t, album.ID).MediaURLs; len(got) != 2 || got[0] != a1.PublicURL {
		t.Fatalf("dry-run changed media_urls to %v", got)
	}

	orgID := domain.TenantFromContext(f.ctx).OrganizationID
	report := out.String()
	for _, want := range []string{
		fmt.Sprintf(`post=%s workspace="Cleanup workspace" (%s) files=2 size=3.0 MB result=would delete`, album.ID, orgID),
		fmt.Sprintf(`post=%s workspace="Cleanup workspace" (%s) files=1 size=0.5 MB result=would delete`, single.ID, orgID),
		fmt.Sprintf(`post=%s workspace="Cleanup workspace" (%s) files=1 size=4.0 MB result=skip: held`, heldPost.ID, orgID),
		"total: would delete posts=2 files=3 size=3.5 MB; skipped=1 failed=0",
	} {
		if !strings.Contains(report, want+"\n") {
			t.Fatalf("report misses line %q:\n%s", want, report)
		}
	}
	if lines := regexp.MustCompile(`(?m)^post=`).FindAllString(report, -1); len(lines) != 3 {
		t.Fatalf("want one line per post (3), got %d:\n%s", len(lines), report)
	}
	if !strings.HasSuffix(report, "total: would delete posts=2 files=3 size=3.5 MB; skipped=1 failed=0\n") {
		t.Fatalf("totals must be the last line:\n%s", report)
	}
}

type countingLister struct {
	called  bool
	targets []domain.MediaCleanupTarget
}

func (l *countingLister) ListMediaCleanupTargets(context.Context) ([]domain.MediaCleanupTarget, error) {
	l.called = true
	return l.targets, nil
}

func TestBackfillApplyIsRefusedWhileCleanupIsOff(t *testing.T) {
	f := newFixture(t, database.NewInMemoryStore())
	a := f.assetSized(t, "a.png", mib)
	post := f.publishedWith(t, a)
	objects := &fakeObjects{}
	cleaner := New(f.store, objects, fetcherFor(a), "", quiet())

	lister := &countingLister{}
	var out bytes.Buffer
	code := Backfill(f.ctx, lister, cleaner, BackfillOptions{Apply: true, Enabled: false, Out: &out, Sleep: noSleep})
	if code != ExitRefused || out.String() != RefusedMessage+"\n" {
		t.Fatalf("exit = %d, output %q; want 2 and the refusal message", code, out.String())
	}
	if lister.called || len(objects.deletedKeys()) != 0 || !f.assetExists(t, a.ID) {
		t.Fatal("a refused --apply must do nothing at all")
	}

	// Dry-run still works with the flag off.
	out.Reset()
	code = Backfill(f.ctx, f.store, cleaner, BackfillOptions{Apply: false, Enabled: false, Out: &out, Sleep: noSleep})
	if code != ExitOK || !strings.Contains(out.String(), "post="+post.ID) || !strings.Contains(out.String(), "result=would delete") {
		t.Fatalf("dry-run with the flag off: exit %d\n%s", code, out.String())
	}
	if len(objects.deletedKeys()) != 0 || !f.assetExists(t, a.ID) {
		t.Fatal("dry-run deleted something")
	}
}

func TestListMediaCleanupTargetsPicksOnlyPublishedPostsWithMedia(t *testing.T) {
	for name, setup := range fixtures(t) {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			want := map[string]bool{}

			withMedia := f.publishedWith(t, f.asset(t, "a.png"))
			want[withMedia.ID] = true

			commentAsset := f.asset(t, "comment.png")
			commentOnly, err := f.store.CreatePost(f.ctx, &domain.Post{ChannelID: f.channel, Content: "text", MediaType: domain.MediaTypeNone,
				Status: domain.PostStatusScheduled, ScheduledAt: time.Now().UTC().Add(time.Hour),
				Comments: []domain.PostComment{{Content: "look", Attachments: []domain.CommentAttachment{{MediaAssetID: commentAsset.ID}}}}})
			if err != nil {
				t.Fatal(err)
			}
			f.publish(t, commentOnly)
			want[commentOnly.ID] = true

			cleaned := f.publishedWith(t, f.asset(t, "cleaned.png"))
			plan, err := f.store.LoadMediaCleanupPlan(f.ctx, cleaned.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.store.CommitMediaCleanup(f.ctx, cleaned.ID, plan.AllAssets(), []string{bucket + "/" + domain.ThumbnailKey(cleaned.ID)}, func(context.Context) error { return nil }); err != nil {
				t.Fatal(err)
			}
			textOnly := f.post(t, domain.MediaTypeNone)
			f.publish(t, textOnly)
			notPublished := []*domain.Post{
				f.post(t, domain.MediaTypeImage, f.asset(t, "scheduled.png").PublicURL),
				f.postWithStatus(t, domain.PostStatusFailed, domain.MediaTypeImage, f.asset(t, "failed.png").PublicURL),
				f.postWithStatus(t, domain.PostStatusDraft, domain.MediaTypeImage, f.asset(t, "draft.png").PublicURL),
			}
			cancelled := f.post(t, domain.MediaTypeImage, f.asset(t, "cancelled.png").PublicURL)
			if err := f.store.CancelPost(f.ctx, cancelled.ID); err != nil {
				t.Fatal(err)
			}
			notPublished = append(notPublished, cancelled)

			targets, err := f.store.ListMediaCleanupTargets(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			orgID := domain.TenantFromContext(f.ctx).OrganizationID
			got := map[string]bool{}
			for _, tg := range targets {
				if tg.OrganizationID != orgID {
					continue // other tests' workspaces in a shared database
				}
				got[tg.PostID] = true
				if tg.OrganizationName != "Cleanup workspace" {
					t.Fatalf("workspace name = %q", tg.OrganizationName)
				}
			}
			for id := range want {
				if !got[id] {
					t.Fatalf("published post %s with media not listed; got %v", id, got)
				}
			}
			for _, p := range append(notPublished, cleaned, textOnly) {
				if got[p.ID] {
					t.Fatalf("post %s (status %s) must not be listed", p.ID, f.reload(t, p.ID).Status)
				}
			}
			if len(got) != len(want) {
				t.Fatalf("listed %d posts, want %d", len(got), len(want))
			}
		})
	}
}

func TestBackfillApplyCleansEveryPostAcrossWorkspaces(t *testing.T) {
	store := database.NewInMemoryStore()
	f1, f2 := newFixture(t, store), newFixture(t, store)
	a1, a2, a3 := f1.asset(t, "a.png"), f1.asset(t, "b.png"), f2.asset(t, "c.png")
	p1, p2, p3 := f1.publishedWith(t, a1), f1.publishedWith(t, a2), f2.publishedWith(t, a3)

	objects := &fakeObjects{}
	var out bytes.Buffer
	code := Backfill(context.Background(), store, New(store, objects, fetcherFor(a1, a2, a3), "", quiet()),
		BackfillOptions{Apply: true, Enabled: true, Workers: 5, Out: &out, Sleep: noSleep})
	if code != ExitOK {
		t.Fatalf("exit = %d, want 0 when every post succeeds\n%s", code, out.String())
	}
	for _, c := range []struct {
		f fixture
		p *domain.Post
		a *domain.MediaAsset
	}{{f1, p1, a1}, {f1, p2, a2}, {f2, p3, a3}} {
		if c.f.assetExists(t, c.a.ID) {
			t.Fatalf("asset of post %s not deleted", c.p.ID)
		}
		if got := c.f.reload(t, c.p.ID).MediaURLs; len(got) != 1 || got[0] != bucket+"/thumbnails/"+c.p.ID+".jpg" {
			t.Fatalf("post %s media_urls = %v, want its thumbnail", c.p.ID, got)
		}
		if !strings.Contains(out.String(), "post="+c.p.ID) || !strings.Contains(out.String(), "result=deleted") {
			t.Fatalf("report misses post %s:\n%s", c.p.ID, out.String())
		}
	}
	if !strings.Contains(out.String(), "total: deleted posts=3 files=3") {
		t.Fatalf("totals wrong:\n%s", out.String())
	}
}

// failingObjects fails deletes of one storage key.
type failingObjects struct {
	fakeObjects
	failKey string
}

func (f *failingObjects) DeleteObject(ctx context.Context, key string) error {
	if key == f.failKey {
		return errors.New("r2 timeout")
	}
	return f.fakeObjects.DeleteObject(ctx, key)
}

func TestBackfillOneFailingPostDoesNotStopTheOthers(t *testing.T) {
	f := newFixture(t, database.NewInMemoryStore())
	bad, ok1, ok2 := f.asset(t, "bad.png"), f.asset(t, "ok1.png"), f.asset(t, "ok2.png")
	badPost, okPost1, okPost2 := f.publishedWith(t, bad), f.publishedWith(t, ok1), f.publishedWith(t, ok2)

	objects := &failingObjects{failKey: bad.StorageKey}
	var out bytes.Buffer
	code := Backfill(f.ctx, f.store, New(f.store, objects, fetcherFor(bad, ok1, ok2), "", quiet()),
		BackfillOptions{Apply: true, Enabled: true, Workers: 1, Out: &out, Sleep: noSleep})
	if code != ExitFailures {
		t.Fatalf("exit = %d, want 1 when a post failed\n%s", code, out.String())
	}
	if !regexp.MustCompile(`post=` + badPost.ID + ` .* result=failed: .*r2 timeout`).MatchString(out.String()) {
		t.Fatalf("failure line missing:\n%s", out.String())
	}
	if !f.assetExists(t, bad.ID) {
		t.Fatal("the failed post must keep its media (one attempt, rolled back)")
	}
	for _, c := range []struct {
		p *domain.Post
		a *domain.MediaAsset
	}{{okPost1, ok1}, {okPost2, ok2}} {
		if f.assetExists(t, c.a.ID) {
			t.Fatalf("post %s after the failure was not cleaned", c.p.ID)
		}
	}
	if !strings.Contains(out.String(), "total: deleted posts=2 files=2 size=0.0 MB; skipped=0 failed=1") {
		t.Fatalf("totals wrong:\n%s", out.String())
	}
}

// gatedCleaner measures how many posts are in flight; the first `gate` calls wait until that many
// run together, so every worker is proven to take a post before any pause happens.
type gatedCleaner struct {
	mu       sync.Mutex
	inFlight int
	max      int
	calls    int
	gate     int
	reached  chan struct{}
	gateOnce sync.Once
}

func (g *gatedCleaner) Inspect(ctx context.Context, postID string) (Outcome, error) {
	g.mu.Lock()
	g.calls++
	call := g.calls
	g.inFlight++
	if g.inFlight > g.max {
		g.max = g.inFlight
	}
	if g.inFlight == g.gate {
		g.gateOnce.Do(func() { close(g.reached) })
	}
	g.mu.Unlock()
	if call <= g.gate {
		select {
		case <-g.reached:
		case <-time.After(5 * time.Second):
		}
	} else {
		time.Sleep(2 * time.Millisecond)
	}
	g.mu.Lock()
	g.inFlight--
	g.mu.Unlock()
	return Outcome{Result: ResultWouldDelete, Files: 1}, nil
}

func (g *gatedCleaner) Run(ctx context.Context, postID string, _ PictureSource) (Outcome, error) {
	return g.Inspect(ctx, postID)
}

func TestBackfillRunsAtMostFivePostsAtOnceWithOneSecondPausePerWorker(t *testing.T) {
	lister := &countingLister{}
	for i := 0; i < 23; i++ {
		lister.targets = append(lister.targets, domain.MediaCleanupTarget{PostID: fmt.Sprintf("p%02d", i), OrganizationID: "org"})
	}
	cleaner := &gatedCleaner{gate: 5, reached: make(chan struct{})}
	var mu sync.Mutex
	var pauses []time.Duration
	var out bytes.Buffer
	code := Backfill(context.Background(), lister, cleaner, BackfillOptions{
		Apply: false, Enabled: true, Workers: DefaultBackfillWorkers, Pause: DefaultBackfillPause, Out: &out,
		Sleep: func(_ context.Context, d time.Duration) { mu.Lock(); pauses = append(pauses, d); mu.Unlock() },
	})
	if code != ExitOK || cleaner.calls != 23 {
		t.Fatalf("exit %d, %d posts processed, want 0 and 23", code, cleaner.calls)
	}
	if cleaner.max != 5 {
		t.Fatalf("at most %d posts ran at once, want exactly 5 in parallel and never more", cleaner.max)
	}
	// 5 workers each took one post without pausing; every later post was preceded by a 1s pause.
	if len(pauses) != 23-5 {
		t.Fatalf("%d pauses, want %d (one before each post except a worker's first)", len(pauses), 23-5)
	}
	if slices.ContainsFunc(pauses, func(d time.Duration) bool { return d != time.Second }) {
		t.Fatalf("pauses = %v, want 1s each", pauses)
	}
}
