// Package mediacleanup deletes a post's media from object storage after it is published, to save
// storage. A file is deleted only when nothing that may still publish it uses it: a post in a holding
// status (domain.MediaHoldingPostStatuses), a library item (active or archived) or a comment that is not
// posted yet. Cleanup is all or nothing per post: if one file is held, none is deleted.
//
// Once the post's own media is deleted its media_urls is replaced with one small JPEG thumbnail (from
// our own image, else Meta's preview, else the configured placeholder); media_type is kept.
package mediacleanup

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// DefaultRetryDelays are the waits before each retry of a failed cleanup (5 retries, 1h47m in total).
// Retries live in memory: a restart drops them and the backfill script picks the post up later.
var DefaultRetryDelays = []time.Duration{2 * time.Minute, 5 * time.Minute, 10 * time.Minute, 30 * time.Minute, 60 * time.Minute}

// Store is the persistence the cleaner needs (implemented by database.Store).
type Store interface {
	LoadMediaCleanupPlan(ctx context.Context, postID string) (*domain.MediaCleanupPlan, error)
	MediaStillHeld(ctx context.Context, assets []domain.MediaAsset) (bool, error)
	CommitMediaCleanup(ctx context.Context, postID string, assets []domain.MediaAsset, newMediaURLs []string, deleteObjects func(context.Context) error) error
}

// Objects is the object storage the cleaner writes to (implemented by storage.S3Service).
type Objects interface {
	PutObject(ctx context.Context, storageKey, contentType string, data []byte) (string, error)
	DeleteObject(ctx context.Context, storageKey string) error
}

// Fetcher downloads an image over HTTPS.
type Fetcher interface {
	FetchImage(ctx context.Context, rawURL string) ([]byte, error)
}

// PictureSource returns the platform's preview image URL of the published post (nil: none).
type PictureSource = func(ctx context.Context) (string, error)

// Cleaner runs media cleanup for published posts.
type Cleaner struct {
	store          Store
	objects        Objects
	fetch          Fetcher
	placeholderURL string
	logger         *slog.Logger

	retryDelays []time.Duration
	after       func(time.Duration) <-chan time.Time
}

// New builds a cleaner. placeholderURL is used as the thumbnail when none can be made; when it is
// empty such a post is skipped (its media stays).
func New(store Store, objects Objects, fetch Fetcher, placeholderURL string, logger *slog.Logger) *Cleaner {
	if logger == nil {
		logger = slog.Default()
	}
	return &Cleaner{
		store: store, objects: objects, fetch: fetch, placeholderURL: placeholderURL, logger: logger,
		retryDelays: DefaultRetryDelays, after: time.After,
	}
}

// WithClock replaces the retry delays and the timer (tests).
func (c *Cleaner) WithClock(delays []time.Duration, after func(time.Duration) <-chan time.Time) *Cleaner {
	c.retryDelays, c.after = delays, after
	return c
}

// Schedule cleans the post up in the background: once now, then once after each retry delay while it
// keeps failing. It never affects the post's status. ctx must carry the post's tenant; its cancellation
// is ignored so a cleanup started from an HTTP request outlives the request.
func (c *Cleaner) Schedule(ctx context.Context, postID string, picture PictureSource) {
	ctx = context.WithoutCancel(ctx)
	go c.runWithRetries(ctx, postID, picture)
}

func (c *Cleaner) runWithRetries(ctx context.Context, postID string, picture PictureSource) {
	for attempt := 0; ; attempt++ {
		_, err := c.Run(ctx, postID, picture)
		if err == nil {
			return
		}
		if attempt >= len(c.retryDelays) {
			c.logger.Error("media cleanup failed; giving up until the backfill script runs", "post_id", postID, "attempts", attempt+1, "error", err)
			return
		}
		c.logger.Warn("media cleanup failed; will retry", "post_id", postID, "attempt", attempt+1, "retry_in", c.retryDelays[attempt].String(), "error", err)
		<-c.after(c.retryDelays[attempt])
	}
}

// Result says what a cleanup attempt did (or, for Inspect, would do) with one post.
type Result string

const (
	ResultDeleted     Result = "deleted"
	ResultWouldDelete Result = "would delete"
	ResultNothing     Result = "skip: nothing to delete"
	ResultHeld        Result = "skip: held"
	ResultNoThumbnail Result = "skip: no thumbnail and no placeholder"
)

// Outcome is the result of one post with the files (and their recorded size) it concerns.
type Outcome struct {
	Result Result
	Files  int
	Bytes  int64
}

func outcomeOf(r Result, assets []domain.MediaAsset) Outcome {
	o := Outcome{Result: r, Files: len(assets)}
	for _, a := range assets {
		o.Bytes += a.FileSizeBytes
	}
	return o
}

// Inspect reports what Run would do without changing anything: no thumbnail is made and nothing is
// deleted, so a post shown as "would delete" may still be skipped by Run when no thumbnail can be made.
func (c *Cleaner) Inspect(ctx context.Context, postID string) (Outcome, error) {
	plan, err := c.store.LoadMediaCleanupPlan(ctx, postID)
	if err != nil {
		return Outcome{}, err
	}
	assets := plan.AllAssets()
	if plan.Post.Status != domain.PostStatusPublished || len(assets) == 0 {
		return outcomeOf(ResultNothing, nil), nil
	}
	held, err := c.store.MediaStillHeld(ctx, assets)
	if err != nil {
		return Outcome{}, err
	}
	if held {
		return outcomeOf(ResultHeld, assets), nil
	}
	return outcomeOf(ResultWouldDelete, assets), nil
}

// Run makes one cleanup attempt. Nothing to do, a held file or no thumbnail and no placeholder are
// outcomes, not errors (nothing to retry); an error means a failure worth retrying (storage, database).
func (c *Cleaner) Run(ctx context.Context, postID string, picture PictureSource) (Outcome, error) {
	plan, err := c.store.LoadMediaCleanupPlan(ctx, postID)
	if err != nil {
		return Outcome{}, err
	}
	post := plan.Post
	assets := plan.AllAssets()
	if post.Status != domain.PostStatusPublished || len(assets) == 0 {
		return outcomeOf(ResultNothing, nil), nil
	}
	held, err := c.store.MediaStillHeld(ctx, assets)
	if err != nil {
		return Outcome{}, err
	}
	if held {
		c.logger.Info("media cleanup skipped: a file is still used", "post_id", post.ID)
		return outcomeOf(ResultHeld, assets), nil
	}

	// media_urls is replaced only when the post's own files go; comment images alone leave it as is.
	var newMediaURLs []string
	if len(plan.PostAssets) > 0 {
		if thumb, ok := c.thumbnail(ctx, post, picture); ok {
			url, err := c.objects.PutObject(ctx, domain.ThumbnailKey(post.ID), "image/jpeg", thumb)
			if err != nil {
				return Outcome{}, err
			}
			newMediaURLs = []string{url}
		} else if c.placeholderURL != "" {
			newMediaURLs = []string{c.placeholderURL}
		} else {
			c.logger.Warn("media cleanup skipped: no thumbnail could be made and MEDIA_PLACEHOLDER_URL is not set", "post_id", post.ID)
			return outcomeOf(ResultNoThumbnail, assets), nil
		}
	}

	// Files of one post are deleted one after another.
	err = c.store.CommitMediaCleanup(ctx, post.ID, assets, newMediaURLs, func(ctx context.Context) error {
		for _, a := range assets {
			if err := c.objects.DeleteObject(ctx, a.StorageKey); err != nil {
				return err
			}
		}
		return nil
	})
	if errors.Is(err, domain.ErrMediaHeld) {
		c.logger.Info("media cleanup skipped: a file became used meanwhile", "post_id", post.ID)
		return outcomeOf(ResultHeld, assets), nil
	}
	if err != nil {
		return Outcome{}, err
	}
	c.logger.Info("media cleanup done", "post_id", post.ID, "files", len(assets))
	return outcomeOf(ResultDeleted, assets), nil
}

// thumbnail makes the post's JPEG thumbnail: from our own image (the first image of a photo or album
// post, the cover of a video or reel), else from Meta's preview image.
func (c *Cleaner) thumbnail(ctx context.Context, post *domain.Post, picture PictureSource) ([]byte, bool) {
	var own string
	switch post.MediaType {
	case domain.MediaTypeImage, domain.MediaTypeAlbum:
		if len(post.MediaURLs) > 0 {
			own = post.MediaURLs[0]
		}
	case domain.MediaTypeVideo, domain.MediaTypeReel:
		if len(post.MediaURLs) > 1 {
			own = post.MediaURLs[1]
		}
	}
	if own != "" {
		if thumb, err := c.fetchAndResize(ctx, own); err == nil {
			return thumb, true
		} else {
			c.logger.Warn("thumbnail from own media failed; trying Meta's preview", "post_id", post.ID, "error", err)
		}
	}
	if picture == nil {
		return nil, false
	}
	metaURL, err := picture(ctx)
	if err != nil {
		c.logger.Warn("Meta preview image unavailable", "post_id", post.ID, "error", err)
		return nil, false
	}
	thumb, err := c.fetchAndResize(ctx, metaURL)
	if err != nil {
		c.logger.Warn("thumbnail from Meta's preview failed", "post_id", post.ID, "error", err)
		return nil, false
	}
	return thumb, true
}

func (c *Cleaner) fetchAndResize(ctx context.Context, rawURL string) ([]byte, error) {
	data, err := c.fetch.FetchImage(ctx, rawURL)
	if err != nil {
		return nil, err
	}
	return Thumbnail(data)
}
