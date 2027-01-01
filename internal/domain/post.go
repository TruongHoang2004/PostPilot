package domain

import (
	"fmt"
	"strings"
	"time"
)

// Post lifecycle status constants.
const (
	PostStatusDraft           = "DRAFT"
	PostStatusPendingApproval = "PENDING_APPROVAL"
	PostStatusScheduled       = "SCHEDULED"
	PostStatusQueued          = "QUEUED"
	PostStatusProcessing      = "PROCESSING"
	// PostStatusAwaitingPlatform: the platform has everything and is still working; PostPilot asks until it knows.
	PostStatusAwaitingPlatform = "AWAITING_PLATFORM"
	PostStatusPublished        = "PUBLISHED"
	PostStatusFailed           = "FAILED"
	PostStatusCancelled        = "CANCELLED"
	PostStatusRejected         = "REJECTED"
)

// Post comment status constants.
const (
	CommentPending = "PENDING"
	CommentPosted  = "POSTED"
	CommentFailed  = "FAILED"
)

// Comment limits per post.
const (
	MaxCommentsPerPost = 10
	MaxCommentLen      = 8000
)

// MaxAttachmentsPerComment mirrors Facebook: a comment is a message plus at most one attachment.
// Links need no attachment: any number of URLs can sit in the message and the platform linkifies them.
const MaxAttachmentsPerComment = 1

// CommentAttachment links a comment to an uploaded media asset. Only MediaAssetID is input; the
// remaining fields are resolved from the asset when comments are read. After the comment is posted
// the platform holds its own copy, so the asset may be deleted: MediaAssetID and URL are then empty.
type CommentAttachment struct {
	ID           string `json:"id,omitempty"`
	MediaAssetID string `json:"media_asset_id"`
	Position     int    `json:"position,omitempty"`
	URL          string `json:"url,omitempty"`       // media_assets.public_url
	MimeType     string `json:"mime_type,omitempty"` // media_assets.mime_type
}

// CommentDraft is the author's input for one comment.
type CommentDraft struct {
	Content     string              `json:"content"`
	Attachments []CommentAttachment `json:"attachments,omitempty"`
}

// NormalizeCommentDrafts trims, drops empty comments and validates limits and attachment references.
// Whether a referenced asset exists, belongs to the tenant and is an image is checked by the service.
func NormalizeCommentDrafts(in []CommentDraft) ([]CommentDraft, error) {
	out := make([]CommentDraft, 0, len(in))
	for i, c := range in {
		c.Content = strings.TrimSpace(c.Content)
		atts := make([]CommentAttachment, 0, len(c.Attachments))
		for _, a := range c.Attachments {
			if id := strings.TrimSpace(a.MediaAssetID); id != "" {
				atts = append(atts, CommentAttachment{MediaAssetID: id})
			}
		}
		if len(atts) > MaxAttachmentsPerComment {
			return nil, fmt.Errorf("comments[%d]: a comment can have at most %d attachment", i, MaxAttachmentsPerComment)
		}
		c.Attachments = atts
		if c.Content == "" && len(atts) == 0 {
			continue
		}
		if len([]rune(c.Content)) > MaxCommentLen {
			return nil, fmt.Errorf("comments[%d]: message must be at most %d characters", i, MaxCommentLen)
		}
		out = append(out, c)
	}
	if len(out) > MaxCommentsPerPost {
		return nil, fmt.Errorf("a post can have at most %d comments", MaxCommentsPerPost)
	}
	return out, nil
}

// CommentDrafts turns stored comments back into author input (used to copy library comments onto posts).
func CommentDrafts(in []PostComment) []CommentDraft {
	out := make([]CommentDraft, 0, len(in))
	for _, c := range in {
		d := CommentDraft{Content: c.Content}
		for _, a := range c.Attachments {
			if a.MediaAssetID != "" {
				d.Attachments = append(d.Attachments, CommentAttachment{MediaAssetID: a.MediaAssetID})
			}
		}
		out = append(out, d)
	}
	return out
}

// PostComment is a comment the system posts under a published post (one post has many). The same
// entity also serves as a template on a content-library item: exactly one of PostID / LibraryItemID
// is set, and library comments are never posted themselves.
type PostComment struct {
	ID                string              `json:"id"`
	OrganizationID    string              `json:"organization_id,omitempty"`
	PostID            string              `json:"post_id,omitempty"`
	LibraryItemID     string              `json:"library_item_id,omitempty"`
	Position          int                 `json:"position"`
	Content           string              `json:"content"`
	Attachments       []CommentAttachment `json:"attachments,omitempty"`
	Status            string              `json:"status"`
	ExternalCommentID string              `json:"external_comment_id,omitempty"`
	Error             string              `json:"error,omitempty"`
	PostedAt          *time.Time          `json:"posted_at,omitempty"`
	CreatedAt         time.Time           `json:"created_at"`
}

// Queue tier constants.
const (
	QueueTierFast  = "FAST"  // For NONE, LINK, IMAGE, ALBUM
	QueueTierHeavy = "HEAVY" // For VIDEO, REEL
	// QueueTierUpload is for jobs of platforms with SendsFiles. A post never carries it: its worker passes the job on.
	QueueTierUpload = "UPLOAD"
)

// Post is the core Aggregate Root of the "Post & Publishing" bounded context.
type Post struct {
	ID             string `json:"id"`
	OrganizationID string `json:"organization_id"`
	BatchID        string `json:"batch_id,omitempty"`
	BatchName      string `json:"batch_name,omitempty"`
	LibraryItemID  string `json:"library_item_id,omitempty"`
	// DeleteAfterPublish soft-deletes the source library item once this post is published.
	DeleteAfterPublish bool `json:"delete_after_publish"`
	// PlatformOptions holds the options of the post's own platform only.
	PlatformOptions PlatformOptions `json:"platform_options,omitempty"`
	// Comments are posted under the post, in order, right after it is published. Their outcome is
	// tracked per comment and never changes Status. Loaded on demand (detail view), not in lists.
	Comments          []PostComment `json:"comments,omitempty"`
	ChannelGroupID    string        `json:"channel_group_id,omitempty"`
	ChannelID         string        `json:"channel_id"`
	ChannelName       string        `json:"channel_name,omitempty"`
	Platform          PlatformType  `json:"platform,omitempty"`
	ExternalChannelID string        `json:"external_channel_id,omitempty"`
	Content           string        `json:"content"`
	LinkURL           string        `json:"link_url,omitempty"`
	MediaType         string        `json:"media_type"`
	MediaURLs         []string      `json:"media_urls"`
	Status            string        `json:"status"`
	QueueTier         string        `json:"queue_tier"`
	ScheduledAt       time.Time     `json:"scheduled_at"`
	PublishedAt       *time.Time    `json:"published_at,omitempty"`
	ExternalPostID    string        `json:"external_post_id,omitempty"`
	SubmittedBy       string        `json:"submitted_by,omitempty"`
	ReviewedBy        string        `json:"reviewed_by,omitempty"`
	ReviewedAt        *time.Time    `json:"reviewed_at,omitempty"`
	RejectionNote     string        `json:"rejection_note,omitempty"`
	RetryCount        int           `json:"retry_count"`
	MaxRetries        int           `json:"max_retries"`
	NextRetryAt       *time.Time    `json:"next_retry_at,omitempty"`
	LastErrorCode     int           `json:"last_error_code,omitempty"`
	LastErrorMessage  string        `json:"last_error_message,omitempty"`
	// PublishRun, OutcomeUnknown and EncryptedPublishHandle: see run.go. Clients see publication_unconfirmed instead.
	PublishRun     string `json:"-"`
	OutcomeUnknown bool   `json:"-"`
	// EncryptedPublishHandle is the sealed PublishHandle of the publication that is open at the platform; empty: none.
	EncryptedPublishHandle string    `json:"-"`
	CreatedBy              string    `json:"created_by"`
	CreatedAt              time.Time `json:"created_at"`
	UpdatedAt              time.Time `json:"updated_at"`
}

// DetermineQueueTier automatically routes the post to FAST or HEAVY queue based on media type.
func DetermineQueueTier(mediaType string) string {
	if IsHeavyMedia(mediaType) {
		return QueueTierHeavy
	}
	return QueueTierFast
}

// IsTerminal returns true if the post is in a final state (PUBLISHED or CANCELLED).
func (p *Post) IsTerminal() bool {
	return p.Status == PostStatusPublished || p.Status == PostStatusCancelled
}

// CanCancel checks business invariants to determine if a post can be cancelled.
func (p *Post) CanCancel() bool {
	return p.Status == PostStatusDraft ||
		p.Status == PostStatusScheduled ||
		p.Status == PostStatusQueued ||
		p.Status == PostStatusFailed ||
		p.Status == PostStatusPendingApproval ||
		p.Status == PostStatusRejected
}

// CanUnschedule reports whether the post may go back to being a draft. A post that may be public may not: the draft
// would look as if it was never sent.
func (p *Post) CanUnschedule() bool { return p.CanCancel() && !p.MayBePublic() }

// CanReview checks if a post is in a reviewable state (PENDING_APPROVAL).
func (p *Post) CanReview() bool {
	return p.Status == PostStatusPendingApproval
}

// Approve transitions a pending post to APPROVED and sets status to QUEUED (if due) or SCHEDULED.
func (p *Post) Approve(reviewerID string, now time.Time) {
	t := now.UTC()
	p.ReviewedBy = reviewerID
	p.ReviewedAt = &t
	p.RejectionNote = ""
	p.UpdatedAt = t
	if p.ScheduledAt.Before(t) || p.ScheduledAt.Equal(t) {
		p.Status = PostStatusQueued
	} else {
		p.Status = PostStatusScheduled
	}
}

// Reject transitions a pending post to REJECTED with a reviewer explanation note.
func (p *Post) Reject(reviewerID, note string, now time.Time) {
	t := now.UTC()
	p.Status = PostStatusRejected
	p.ReviewedBy = reviewerID
	p.RejectionNote = note
	p.ReviewedAt = &t
	p.UpdatedAt = t
}

// Resubmit resets a rejected or draft post back to PENDING_APPROVAL.
func (p *Post) Resubmit(now time.Time) {
	t := now.UTC()
	p.Status = PostStatusPendingApproval
	p.RejectionNote = ""
	p.ReviewedBy = ""
	p.ReviewedAt = nil
	p.UpdatedAt = t
}

// PrepareForCreation applies domain defaults when creating a new Post aggregate.
func (p *Post) PrepareForCreation(publishNow bool, now time.Time) {
	p.MediaType = NormalizeMediaType(p.MediaType, p.LinkURL)
	p.QueueTier = DetermineQueueTier(p.MediaType)
	if p.ScheduledAt.IsZero() || publishNow {
		p.ScheduledAt = now.UTC()
	} else {
		p.ScheduledAt = p.ScheduledAt.UTC()
	}
	if publishNow {
		p.Status = PostStatusQueued
	} else if p.Status == "" {
		p.Status = PostStatusScheduled
	}
	if p.MaxRetries <= 0 {
		p.MaxRetries = 3
	}
	if p.CreatedBy == "" {
		p.CreatedBy = "admin"
	}
}

// MediaAttachments returns normalized MediaAttachment value objects.
func (p *Post) MediaAttachments() []MediaAttachment {
	items := make([]MediaAttachment, 0, len(p.MediaURLs))
	for i, u := range p.MediaURLs {
		items = append(items, MediaAttachment{
			URL:      u,
			Format:   p.MediaType,
			Position: i + 1,
		})
	}
	return items
}

// PublishLog records audit details for each external platform publishing step.
type PublishLog struct {
	ID             string    `json:"id"`
	PostID         string    `json:"post_id"`
	ChannelID      string    `json:"channel_id"`
	AttemptNumber  int       `json:"attempt_number"`
	Action         string    `json:"action"`
	HTTPStatus     int       `json:"http_status"`
	ErrorCode      int       `json:"error_code"`
	ErrorSubcode   int       `json:"error_subcode"`
	RequestSummary string    `json:"request_summary"`
	ResponseBody   string    `json:"response_body"`
	DurationMs     int64     `json:"duration_ms"`
	CreatedAt      time.Time `json:"created_at"`
}

// PublishJobPayload is the JSON message enqueued in Redis for worker processing.
type PublishJobPayload struct {
	OrganizationID string    `json:"organization_id"`
	PostID         string    `json:"post_id"`
	ChannelID      string    `json:"channel_id"`
	QueueTier      string    `json:"queue_tier"`
	Attempt        int       `json:"attempt"`
	EnqueuedAt     time.Time `json:"enqueued_at"`
	RunID          string    `json:"run_id,omitempty"` // empty in jobs from before runs existed
	// Anew: a person wants the post sent again if the platform still does not confirm the open publication. A job that
	// recovery pushes again has lost this wish and only asks.
	Anew bool `json:"anew,omitempty"`
}

// SystemStats aggregates high-level dashboard metrics.
type SystemStats struct {
	TotalChannels        int `json:"total_channels"`
	ActiveChannels       int `json:"active_channels"`
	ScheduledPosts       int `json:"scheduled_posts"`
	QueuedPosts          int `json:"queued_posts"`
	PublishedPosts       int `json:"published_posts"`
	FailedPosts          int `json:"failed_posts"`
	PendingApprovalPosts int `json:"pending_approval_posts"`
	RejectedPosts        int `json:"rejected_posts"`
	FastQueueDepth       int `json:"fast_queue_depth"`
	HeavyQueueDepth      int `json:"heavy_queue_depth"`
	UploadQueueDepth     int `json:"upload_queue_depth"`
}

// CanResubmit reports whether an author may send the post to review (a draft, or one a reviewer rejected).
func (p *Post) CanResubmit() bool {
	return p.Status == PostStatusDraft || p.Status == PostStatusRejected
}

// CanEdit reports whether content and schedule may still be changed by an author. A post that may be public may not: a
// new time or text would send it a second time.
func (p *Post) CanEdit() bool {
	if p.MayBePublic() {
		return false
	}
	for _, s := range EditablePostStatuses() {
		if p.Status == s {
			return true
		}
	}
	return false
}

// ApplyPatch updates the aggregate in memory. A FAILED post that receives a new time returns to
// SCHEDULED with its retry budget reset so the scheduler treats the new time as a fresh attempt;
// a content-only edit of a FAILED post keeps it FAILED. RequireReview sends the post back to
// PENDING_APPROVAL and clears the previous decision.
func (p *Post) ApplyPatch(patch PostPatch, now time.Time) error {
	if patch.Resubmit {
		if !p.CanResubmit() {
			return ErrPostNotEditable
		}
	} else if !p.CanEdit() {
		return ErrPostNotEditable
	}
	if patch.Content != nil {
		p.Content = *patch.Content
	}
	if patch.LinkURL != nil {
		p.LinkURL = *patch.LinkURL
	}
	if patch.MediaType != nil {
		p.MediaType = *patch.MediaType
	}
	if patch.MediaURLs != nil {
		p.MediaURLs = append([]string{}, (*patch.MediaURLs)...)
	}
	if p.MediaURLs == nil {
		p.MediaURLs = []string{}
	}
	if patch.PlatformOptions != nil {
		p.PlatformOptions = patch.PlatformOptions.Clone()
	}
	p.MediaType = NormalizeMediaType(p.MediaType, p.LinkURL)
	p.QueueTier = DetermineQueueTier(p.MediaType)
	if patch.ScheduledAt != nil {
		p.ScheduledAt = patch.ScheduledAt.UTC()
		if p.Status == PostStatusFailed {
			p.Status = PostStatusScheduled
			p.RetryCount = 0
			p.NextRetryAt = nil
			p.LastErrorCode = 0
			p.LastErrorMessage = ""
		}
	}
	if patch.RequireReview {
		p.Status = PostStatusPendingApproval
		p.ReviewedBy = ""
		p.ReviewedAt = nil
		p.RejectionNote = ""
		p.RetryCount = 0
		p.NextRetryAt = nil
		if patch.SubmittedBy != "" {
			p.SubmittedBy = patch.SubmittedBy
		}
	}
	p.UpdatedAt = now.UTC()
	return nil
}
