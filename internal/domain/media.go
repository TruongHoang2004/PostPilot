package domain

import (
	"context"
	"errors"
	"io"
	"strings"
	"time"
)

// Post media format constants (abstracted for all social publishing platforms).
const (
	MediaTypeNone  = "NONE"  // Text-only
	MediaTypeLink  = "LINK"  // Text + Link preview
	MediaTypeImage = "IMAGE" // Single photo
	MediaTypeAlbum = "ALBUM" // Multi-photo / Gallery / Carousel
	MediaTypeVideo = "VIDEO" // Standard video (Long-form / Chunked upload)
	MediaTypeReel  = "REEL"  // Short vertical video 9:16 (Reels / Shorts / TikTok)
)

func isKnownMediaType(mediaType string) bool {
	switch mediaType {
	case MediaTypeNone, MediaTypeLink, MediaTypeImage, MediaTypeAlbum, MediaTypeVideo, MediaTypeReel:
		return true
	default:
		return false
	}
}

// NormalizeMediaType normalizes the media format based on post input data.
func NormalizeMediaType(mediaType string, linkURL string) string {
	cleaned := strings.ToUpper(strings.TrimSpace(mediaType))
	if cleaned == "" {
		if strings.TrimSpace(linkURL) != "" {
			return MediaTypeLink
		}
		return MediaTypeNone
	}
	return cleaned
}

// IsHeavyMedia checks if the media format requires processing in the heavy queue (Video/Reel).
func IsHeavyMedia(mediaType string) bool {
	switch strings.ToUpper(strings.TrimSpace(mediaType)) {
	case MediaTypeVideo, MediaTypeReel:
		return true
	default:
		return false
	}
}

// MediaAttachment is a Value Object representing a media file attached to a post.
type MediaAttachment struct {
	URL      string `json:"url"`
	Format   string `json:"format"`
	Position int    `json:"position"`
}

// MediaAsset represents a media asset stored in Local / S3 / MinIO / CDN storage.
type MediaAsset struct {
	ID              string    `json:"id"`
	OrganizationID  string    `json:"organization_id"`
	FileName        string    `json:"file_name"`
	StorageKey      string    `json:"storage_key"`
	PublicURL       string    `json:"public_url"`
	MimeType        string    `json:"mime_type"`
	FileSizeBytes   int64     `json:"file_size_bytes"`
	DurationSeconds int       `json:"duration_seconds"`
	CreatedAt       time.Time `json:"created_at"`
}

// IsVideo checks if the media asset is a video file.
func (m MediaAsset) IsVideo() bool {
	return strings.HasPrefix(strings.ToLower(m.MimeType), "video/")
}

// IsImage checks if the media asset is an image file.
func (m MediaAsset) IsImage() bool {
	return strings.HasPrefix(strings.ToLower(m.MimeType), "image/")
}

var (
	// ErrMediaNotFound: PostPilot has no such file for this post, or its upload was never finished.
	ErrMediaNotFound = errors.New("a media file of the post is not stored in PostPilot")
	// ErrMediaChanged: the file was written again after the approval of the post. An upload link works for 15 minutes.
	ErrMediaChanged = errors.New("a media file of the post was changed after the approval")
)

// MediaInfo is what the storage says about a file.
type MediaInfo struct {
	Size     int64     // -1: the storage did not say, only from Stat
	Modified time.Time // when its content was written
	Version  string    // another one whenever the content is another one
	Encoded  bool      // stored with a Content-Encoding: a browser may show another file than the one that is stored
}

// MediaStream is a media file that is being read. Whoever opened it closes the body.
type MediaStream struct {
	MediaInfo               // of the whole file
	Body      io.ReadCloser // from the requested offset to the end
}

// MediaSource reads stored media files without their public address. Its errors never hold an address or a key.
type MediaSource interface {
	Stat(ctx context.Context, storageKey string) (MediaInfo, error)
	// Open reads a file from an offset to its end.
	Open(ctx context.Context, storageKey string, offset int64) (*MediaStream, error)
	// Address is where others read the file today.
	Address(storageKey string) string
}

// ThumbnailKeyPrefix is the object-storage prefix of the small JPEG kept for a post after its media is
// cleaned up. Thumbnails have no media_assets row, so cleanup never deletes them and a URL under this
// prefix counts as "not found" when a new post or library item references it.
const ThumbnailKeyPrefix = "thumbnails/"

// ThumbnailKey is the storage key of a post's thumbnail.
func ThumbnailKey(postID string) string { return ThumbnailKeyPrefix + postID + ".jpg" }

// ErrMediaHeld means a file of the post is still used by something that may publish it later, so the
// post's media cleanup is skipped as a whole.
var ErrMediaHeld = errors.New("media is still used by another post, library item or unposted comment")

// MediaNotFoundError lists media URLs in PostPilot's bucket that have no media asset any more (for
// example cleaned up after publishing). Posts and library items referencing them are refused.
type MediaNotFoundError struct {
	URLs []string
}

func (e *MediaNotFoundError) Error() string {
	return "media no longer exists: " + strings.Join(e.URLs, ", ")
}

// MediaHoldingPostStatuses are the post statuses that keep a file alive: the post may still be published
// (or retried / resubmitted after an edit). AWAITING_PLATFORM holds too: the platform may still fetch the
// file (TikTok pulls it from its URL), and a post that fails after waiting is sent again. PUBLISHED and
// CANCELLED posts never hold a file.
var MediaHoldingPostStatuses = []string{
	PostStatusDraft, PostStatusPendingApproval, PostStatusScheduled, PostStatusQueued,
	PostStatusProcessing, PostStatusAwaitingPlatform, PostStatusFailed, PostStatusRejected,
}

// OwnedMediaURLs returns the URLs that live in PostPilot's bucket (under baseURL). An empty baseURL
// means ownership is unknown, so nothing is treated as owned.
func OwnedMediaURLs(baseURL string, urls []string) []string {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return nil
	}
	var out []string
	for _, u := range urls {
		if strings.HasPrefix(u, base+"/") {
			out = append(out, u)
		}
	}
	return out
}

// MediaCleanupPlan is what a published post's media cleanup would remove.
type MediaCleanupPlan struct {
	Post *Post
	// PostAssets are the media assets of the post's organization whose public URL is in post.MediaURLs.
	PostAssets []MediaAsset
	// CommentAssets are the media assets attached to the post's comments.
	CommentAssets []MediaAsset
}

// AllAssets returns PostAssets and CommentAssets without duplicates.
func (p *MediaCleanupPlan) AllAssets() []MediaAsset {
	seen := map[string]bool{}
	var out []MediaAsset
	for _, list := range [][]MediaAsset{p.PostAssets, p.CommentAssets} {
		for _, a := range list {
			if !seen[a.ID] {
				seen[a.ID] = true
				out = append(out, a)
			}
		}
	}
	return out
}

// MediaCleanupTarget is a published post that still has media assets behind its media URLs or its
// comments' attachments, with its workspace (the backfill script processes all of them).
type MediaCleanupTarget struct {
	PostID           string
	OrganizationID   string
	OrganizationName string
}
