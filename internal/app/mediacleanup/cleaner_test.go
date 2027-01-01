package mediacleanup

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"log/slog"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/database"
	_ "github.com/TruongHoang2004/PostPilot/internal/database/pgdriver"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

const bucket = "https://media.example.com"

type fakeObjects struct {
	mu        sync.Mutex
	puts      map[string][]byte
	deleted   []string
	deleteErr error
}

func (f *fakeObjects) PutObject(_ context.Context, key, _ string, data []byte) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.puts == nil {
		f.puts = map[string][]byte{}
	}
	f.puts[key] = data
	return bucket + "/" + key, nil
}

func (f *fakeObjects) DeleteObject(_ context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deleteErr != nil {
		return f.deleteErr
	}
	f.deleted = append(f.deleted, key)
	return nil
}

func (f *fakeObjects) deletedKeys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.deleted...)
}

// fakeFetcher serves a 640x480 PNG for every URL it knows.
type fakeFetcher struct{ known map[string]bool }

func (f fakeFetcher) FetchImage(_ context.Context, rawURL string) ([]byte, error) {
	if !f.known[rawURL] {
		return nil, errors.New("not found")
	}
	img := image.NewRGBA(image.Rect(0, 0, 640, 480))
	for x := 0; x < 640; x++ {
		for y := 0; y < 480; y++ {
			img.Set(x, y, color.RGBA{200, 30, 30, 255})
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes(), nil
}

type fixture struct {
	store   database.Store
	ctx     context.Context
	channel string
}

// fixtures returns the in-memory store and, when POSTPILOT_TEST_DATABASE_URL is set, a real PostgreSQL.
func fixtures(t *testing.T) map[string]func(t *testing.T) fixture {
	out := map[string]func(t *testing.T) fixture{
		"memory": func(t *testing.T) fixture { return newFixture(t, database.NewInMemoryStore()) },
	}
	if dsn := os.Getenv("POSTPILOT_TEST_DATABASE_URL"); dsn != "" {
		out["postgres"] = func(t *testing.T) fixture {
			db, err := sql.Open("postgres", dsn)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Close() })
			if _, err := database.NewMigrator(db, slog.New(slog.NewTextHandler(io.Discard, nil))).Up(t.Context()); err != nil {
				t.Fatal(err)
			}
			f := newFixture(t, database.NewPostgresStore(db))
			orgID := domain.TenantFromContext(f.ctx).OrganizationID
			t.Cleanup(func() { db.ExecContext(context.Background(), "DELETE FROM organizations WHERE id=$1", orgID) })
			return f
		}
	}
	return out
}

func newFixture(t *testing.T, store database.Store) fixture {
	t.Helper()
	user := &domain.User{Email: uid() + "@cleanup.test", FullName: "Cleanup", PasswordHash: "h", IsActive: true}
	user, org, err := store.RegisterAccount(t.Context(), user, "Cleanup workspace")
	if err != nil {
		t.Fatal(err)
	}
	ctx := domain.WithTenantContext(t.Context(), &domain.TenantContext{OrganizationID: org.ID, UserID: user.ID, OrgRole: domain.OrgRoleOwner})
	ch, err := store.UpsertChannel(ctx, &domain.Channel{Name: "Page", ExternalID: uid(), Platform: domain.PlatformFacebook, EncryptedAccessToken: "x", TokenStatus: domain.TokenStatusActive, IsActive: true})
	if err != nil {
		t.Fatal(err)
	}
	return fixture{store: store, ctx: ctx, channel: ch.ID}
}

func (f fixture) asset(t *testing.T, name string) *domain.MediaAsset {
	t.Helper()
	key := "uploads/20261230/" + uid() + "_" + name
	a, err := f.store.CreateMediaAsset(f.ctx, &domain.MediaAsset{FileName: name, StorageKey: key, PublicURL: bucket + "/" + key, MimeType: "image/png", FileSizeBytes: 10})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func (f fixture) post(t *testing.T, mediaType string, urls ...string) *domain.Post {
	t.Helper()
	return f.postWithStatus(t, domain.PostStatusScheduled, mediaType, urls...)
}

func (f fixture) postWithStatus(t *testing.T, status, mediaType string, urls ...string) *domain.Post {
	t.Helper()
	p, err := f.store.CreatePost(f.ctx, &domain.Post{ChannelID: f.channel, Content: "hello", MediaType: mediaType, MediaURLs: urls,
		Status: status, ScheduledAt: time.Now().UTC().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func (f fixture) publish(t *testing.T, p *domain.Post) {
	t.Helper()
	if _, err := f.store.MarkPostPublished(f.ctx, p.ID, domain.Publication{Run: p.PublishRun, ExternalPostID: "fb_" + p.ID, PublishedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
}

func (f fixture) reload(t *testing.T, id string) *domain.Post {
	t.Helper()
	p, err := f.store.GetPostByID(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func (f fixture) assetExists(t *testing.T, id string) bool {
	t.Helper()
	_, err := f.store.GetMediaAsset(f.ctx, id)
	return err == nil
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestPublishedPostMediaIsDeletedAndReplacedByThumbnail(t *testing.T) {
	for name, setup := range fixtures(t) {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			first, second := f.asset(t, "a.png"), f.asset(t, "b.png")
			post := f.post(t, domain.MediaTypeAlbum, first.PublicURL, second.PublicURL)
			f.publish(t, post)

			objects := &fakeObjects{}
			c := New(f.store, objects, fakeFetcher{known: map[string]bool{first.PublicURL: true}}, "", quiet())
			if _, err := c.Run(f.ctx, post.ID, nil); err != nil {
				t.Fatal(err)
			}

			if got := objects.deletedKeys(); len(got) != 2 || !contains(got, first.StorageKey) || !contains(got, second.StorageKey) {
				t.Fatalf("deleted objects = %v, want both album files", got)
			}
			if f.assetExists(t, first.ID) || f.assetExists(t, second.ID) {
				t.Fatal("media_assets rows must be deleted")
			}
			thumb, ok := objects.puts["thumbnails/"+post.ID+".jpg"]
			if !ok {
				t.Fatalf("thumbnail not written at thumbnails/<post_id>.jpg; puts=%v", keys(objects.puts))
			}
			cfg, format, err := image.DecodeConfig(bytes.NewReader(thumb))
			if err != nil || format != "jpeg" || cfg.Width != ThumbnailWidth || cfg.Height != 240 {
				t.Fatalf("thumbnail = %s %dx%d (%v), want jpeg 320x240", format, cfg.Width, cfg.Height, err)
			}
			got := f.reload(t, post.ID)
			if len(got.MediaURLs) != 1 || got.MediaURLs[0] != bucket+"/thumbnails/"+post.ID+".jpg" {
				t.Fatalf("media_urls = %v, want only the thumbnail", got.MediaURLs)
			}
			if got.MediaType != domain.MediaTypeAlbum {
				t.Fatalf("media_type = %s, must stay ALBUM", got.MediaType)
			}
		})
	}
}

// A post in AWAITING_PLATFORM holds its files: TikTok may still fetch the video from its URL, and a post that fails after
// waiting is sent again. Named here on its own, because the test above follows the list it checks.
func TestPostAwaitingThePlatformHoldsTheFile(t *testing.T) {
	for name, setup := range fixtures(t) {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			shared := f.asset(t, "shared.png")
			published := f.post(t, domain.MediaTypeImage, shared.PublicURL)
			waiting := f.postWithStatus(t, domain.PostStatusAwaitingPlatform, domain.MediaTypeImage, shared.PublicURL)
			f.publish(t, published)
			if got := f.reload(t, waiting.ID).Status; got != domain.PostStatusAwaitingPlatform {
				t.Fatalf("holder status = %s", got)
			}
			objects := &fakeObjects{}
			c := New(f.store, objects, fakeFetcher{known: map[string]bool{shared.PublicURL: true}}, "", quiet())
			if _, err := c.Run(f.ctx, published.ID, nil); err != nil {
				t.Fatal(err)
			}
			if got := objects.deletedKeys(); len(got) != 0 {
				t.Fatalf("a post waiting for the platform uses the file; deleted %v", got)
			}
			if !f.assetExists(t, shared.ID) {
				t.Fatal("media asset deleted although held")
			}
		})
	}
}

func TestUnpublishedPostHoldsTheFile(t *testing.T) {
	for name, setup := range fixtures(t) {
		t.Run(name, func(t *testing.T) {
			for _, status := range domain.MediaHoldingPostStatuses {
				t.Run(status, func(t *testing.T) {
					f := setup(t)
					shared := f.asset(t, "shared.png")
					published := f.post(t, domain.MediaTypeImage, shared.PublicURL)
					other := f.postWithStatus(t, status, domain.MediaTypeImage, shared.PublicURL)
					f.publish(t, published)
					if got := f.reload(t, other.ID).Status; got != status {
						t.Fatalf("holder status = %s, want %s", got, status)
					}

					objects := &fakeObjects{}
					c := New(f.store, objects, fakeFetcher{known: map[string]bool{shared.PublicURL: true}}, "", quiet())
					if _, err := c.Run(f.ctx, published.ID, nil); err != nil {
						t.Fatal(err)
					}
					if got := objects.deletedKeys(); len(got) != 0 {
						t.Fatalf("a %s post uses the file, nothing may be deleted; deleted %v", status, got)
					}
					if !f.assetExists(t, shared.ID) {
						t.Fatal("media asset deleted although held")
					}
					if got := f.reload(t, published.ID).MediaURLs; len(got) != 1 || got[0] != shared.PublicURL {
						t.Fatalf("media_urls changed to %v although nothing was deleted", got)
					}
				})
			}
			t.Run("CANCELLED does not hold", func(t *testing.T) {
				f := setup(t)
				shared := f.asset(t, "shared.png")
				published := f.post(t, domain.MediaTypeImage, shared.PublicURL)
				cancelled := f.post(t, domain.MediaTypeImage, shared.PublicURL)
				f.publish(t, published)
				if err := f.store.CancelPost(f.ctx, cancelled.ID); err != nil {
					t.Fatal(err)
				}
				objects := &fakeObjects{}
				c := New(f.store, objects, fakeFetcher{known: map[string]bool{shared.PublicURL: true}}, "", quiet())
				if _, err := c.Run(f.ctx, published.ID, nil); err != nil {
					t.Fatal(err)
				}
				if got := objects.deletedKeys(); len(got) != 1 || got[0] != shared.StorageKey {
					t.Fatalf("deleted = %v, want the shared file", got)
				}
			})
		})
	}
}

func TestFailedCleanupIsRetriedAfter2And5And10And30And60Minutes(t *testing.T) {
	f := newFixture(t, database.NewInMemoryStore())
	a := f.asset(t, "a.png")
	post := f.post(t, domain.MediaTypeImage, a.PublicURL)
	f.publish(t, post)

	objects := &fakeObjects{deleteErr: errors.New("r2 down")}
	var mu sync.Mutex
	var waits []time.Duration
	fire := make(chan time.Time)
	c := New(f.store, objects, fakeFetcher{known: map[string]bool{a.PublicURL: true}}, "", quiet()).
		WithClock(DefaultRetryDelays, func(d time.Duration) <-chan time.Time {
			mu.Lock()
			waits = append(waits, d)
			mu.Unlock()
			return fire
		})
	done := make(chan struct{})
	go func() { c.runWithRetries(f.ctx, post.ID, nil); close(done) }()
	for i := 0; i < 5; i++ {
		select {
		case fire <- time.Now():
		case <-done:
			t.Fatalf("gave up after %d retries, want 5", i)
		case <-time.After(5 * time.Second):
			t.Fatal("retry never waited on the timer")
		}
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("did not give up after the fifth retry")
	}
	want := []time.Duration{2 * time.Minute, 5 * time.Minute, 10 * time.Minute, 30 * time.Minute, 60 * time.Minute}
	if !slices.Equal(waits, want) {
		t.Fatalf("waits = %v, want %v", waits, want)
	}
	if !f.assetExists(t, a.ID) || f.reload(t, post.ID).MediaURLs[0] != a.PublicURL {
		t.Fatal("a failed cleanup must change nothing (left for the script)")
	}
	if f.reload(t, post.ID).Status != domain.PostStatusPublished {
		t.Fatal("cleanup must never change the post status")
	}

	// A retry that succeeds stops the loop.
	mu.Lock()
	waits = nil
	mu.Unlock()
	done = make(chan struct{})
	go func() { c.runWithRetries(f.ctx, post.ID, nil); close(done) }()
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(waits) == 1 })
	objects.mu.Lock()
	objects.deleteErr = nil
	objects.mu.Unlock()
	fire <- time.Now()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("successful retry did not stop the loop")
	}
	if f.assetExists(t, a.ID) {
		t.Fatal("successful retry must delete the asset")
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func contains(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

func keys(m map[string][]byte) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func uid() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}
