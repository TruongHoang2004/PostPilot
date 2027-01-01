package worker

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// recordingCleaner remembers every post whose media cleanup was scheduled, with the lookup of its preview image.
type recordingCleaner struct {
	mu       sync.Mutex
	posts    []string
	pictures []func(context.Context) (string, error)
}

func (c *recordingCleaner) Schedule(_ context.Context, postID string, picture func(context.Context) (string, error)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.posts = append(c.posts, postID)
	c.pictures = append(c.pictures, picture)
}

func (c *recordingCleaner) scheduled() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.posts)
}

// picturingClips is the CLIPS platform with preview images; it remembers the tokens it was asked with.
type picturingClips struct {
	*clipsPlatform
	asked []string
}

func (p *picturingClips) PictureURL(_ context.Context, token, externalObjectID, _ string) (string, error) {
	p.asked = append(p.asked, token)
	return "https://pictures.example/" + externalObjectID, nil
}

func newPicturingClips(t *testing.T, access string, due bool) (*clipsFixture, *picturingClips) {
	t.Helper()
	f := newClipsFixture(t, access, due)
	plat := &picturingClips{clipsPlatform: f.plat}
	f.useRegistry(t, plat)
	return f, plat
}

// A post published by a run is cleaned up after its comments, and the cleaner reaches the platform's preview image.
func TestPublishedPostSchedulesItsMediaCleanup(t *testing.T) {
	f, plat := newPicturingClips(t, "old", false)
	cleaner := &recordingCleaner{}
	post := f.post(t, "first")
	if err := f.processor().WithMediaCleaner(cleaner).ProcessPostByID(f.ctx, post.ID); err != nil {
		t.Fatal(err)
	}
	if got := cleaner.scheduled(); !slices.Equal(got, []string{post.ID}) {
		t.Fatalf("cleanup scheduled for %q, want only the published post", got)
	}
	f.wantTokens(t, f.plat.commented, "old") // the comments went first
	url, err := cleaner.pictures[0](f.ctx)
	if err != nil || url != "https://pictures.example/clip-1" {
		t.Fatalf("preview %q, %v", url, err)
	}
	f.wantTokens(t, plat.asked, "old")
}

// A post that is not published schedules no cleanup.
func TestFailedPostSchedulesNoMediaCleanup(t *testing.T) {
	f, _ := newPicturingClips(t, "old", false)
	f.plat.refuseAll = true
	cleaner := &recordingCleaner{}
	post := f.post(t)
	if err := f.processor().WithMediaCleaner(cleaner).ProcessPostByID(f.ctx, post.ID); err == nil {
		t.Fatal("want the platform's error")
	}
	if got := cleaner.scheduled(); len(got) != 0 {
		t.Fatalf("cleanup scheduled for %q although nothing was published", got)
	}
}

// The preview image is looked up with a token of the credential service: a due token is refreshed first, like for
// every other call to the platform.
func TestPictureSourceUsesTheCredentialService(t *testing.T) {
	t.Run("due token is refreshed", func(t *testing.T) {
		f, plat := newPicturingClips(t, "old", true)
		url, err := PictureSource(f.store, f.registry, f.creds, f.channel.ID, "clip-1", domain.MediaTypeVideo)(f.ctx)
		if err != nil || url != "https://pictures.example/clip-1" {
			t.Fatalf("preview %q, %v", url, err)
		}
		f.wantTokens(t, plat.asked, "fresh")
		if f.plat.refreshes != 1 {
			t.Fatalf("%d refreshes, want 1", f.plat.refreshes)
		}
	})
	t.Run("valid token is used as it is", func(t *testing.T) {
		f, plat := newPicturingClips(t, "old", false)
		if _, err := PictureSource(f.store, f.registry, f.creds, f.channel.ID, "clip-1", domain.MediaTypeVideo)(f.ctx); err != nil {
			t.Fatal(err)
		}
		f.wantTokens(t, plat.asked, "old")
		if f.plat.refreshes != 0 {
			t.Fatalf("%d refreshes, want none", f.plat.refreshes)
		}
	})
	t.Run("refresh refused", func(t *testing.T) {
		f, plat := newPicturingClips(t, "old", true)
		f.plat.refreshErr = errLeaky
		if _, err := PictureSource(f.store, f.registry, f.creds, f.channel.ID, "clip-1", domain.MediaTypeVideo)(f.ctx); err == nil {
			t.Fatal("want the credential error")
		}
		f.wantTokens(t, plat.asked)
	})
}
