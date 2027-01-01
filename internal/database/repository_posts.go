package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// ----------------------------------------------------------------------------
// Shared post row mapping (PostgresStore)
// ----------------------------------------------------------------------------

// postSelectColumns is the single column list used by every post read so the scan order stays in one place.
const postSelectColumns = `p.id, p.organization_id::text, p.channel_id, COALESCE(c.name, ''), COALESCE(c.platform, 'FACEBOOK'), COALESCE(c.external_id, ''),
	       COALESCE(p.channel_group_id::text, ''), COALESCE(p.batch_id::text, ''), COALESCE(b.name, ''),
	       p.content, p.link_url, p.media_type, p.media_urls::text, p.status, p.queue_tier,
	       p.scheduled_at::text, COALESCE(p.published_at::text, ''), p.external_post_id,
	       COALESCE(p.submitted_by::text, ''), COALESCE(p.reviewed_by::text, ''), COALESCE(p.reviewed_at::text, ''), p.rejection_note,
	       p.retry_count::text, p.max_retries::text, COALESCE(p.next_retry_at::text, ''), p.last_error_code::text, p.last_error_message,
	       p.created_by, p.created_at::text, p.updated_at::text,
	       COALESCE(p.library_item_id::text, ''), p.delete_after_publish::text,
	       p.publish_run, p.outcome_unknown::text, p.encrypted_publish_handle, p.platform_options::text`

const postSelectFrom = ` FROM posts p
	LEFT JOIN channels c ON c.id = p.channel_id
	LEFT JOIN post_batches b ON b.id = p.batch_id `

var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// isUUID guards uuid-typed predicates so indexes are used natively and malformed ids simply match nothing.
func isUUID(v string) bool { return uuidPattern.MatchString(v) }

// enrichPostChannel copies display fields from the channel onto the post.
func enrichPostChannel(post *domain.Post, ch *domain.Channel) {
	if ch == nil {
		return
	}
	post.ChannelName = ch.Name
	post.Platform = ch.Platform
	post.ExternalChannelID = ch.ExternalID
}

type rowScanner interface {
	Scan(dest ...any) error
}

type sqlRunner interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func scanPost(sc rowScanner) (*domain.Post, error) {
	var post domain.Post
	var orgIDStr, platformStr, groupIDStr, batchIDStr, mediaStr, schedStr, pubStr string
	var subStr, revStr, revAtStr, retryStr, maxRetryStr, nextRetryStr, errCodeStr, createdStr, updatedStr, deleteFlagStr, unknownStr, optionsStr string
	if err := sc.Scan(
		&post.ID, &orgIDStr, &post.ChannelID, &post.ChannelName, &platformStr, &post.ExternalChannelID,
		&groupIDStr, &batchIDStr, &post.BatchName,
		&post.Content, &post.LinkURL, &post.MediaType, &mediaStr, &post.Status, &post.QueueTier,
		&schedStr, &pubStr, &post.ExternalPostID,
		&subStr, &revStr, &revAtStr, &post.RejectionNote,
		&retryStr, &maxRetryStr, &nextRetryStr, &errCodeStr, &post.LastErrorMessage,
		&post.CreatedBy, &createdStr, &updatedStr,
		&post.LibraryItemID, &deleteFlagStr,
		&post.PublishRun, &unknownStr, &post.EncryptedPublishHandle, &optionsStr,
	); err != nil {
		return nil, err
	}
	post.PlatformOptions = readOptions(optionsStr)
	post.OrganizationID = orgIDStr
	post.DeleteAfterPublish = pgBool(deleteFlagStr)
	post.OutcomeUnknown = pgBool(unknownStr)
	post.ChannelGroupID = groupIDStr
	post.BatchID = batchIDStr
	post.SubmittedBy = subStr
	post.ReviewedBy = revStr
	if revAtStr != "" {
		t := parsePGTime(revAtStr)
		post.ReviewedAt = &t
	}
	post.Platform = domain.NormalizePlatform(domain.PlatformType(platformStr))
	_ = json.Unmarshal([]byte(mediaStr), &post.MediaURLs)
	if post.MediaURLs == nil {
		post.MediaURLs = []string{}
	}
	post.ScheduledAt = parsePGTime(schedStr)
	if pubStr != "" {
		t := parsePGTime(pubStr)
		post.PublishedAt = &t
	}
	if nextRetryStr != "" {
		t := parsePGTime(nextRetryStr)
		post.NextRetryAt = &t
	}
	post.RetryCount, _ = strconv.Atoi(retryStr)
	post.MaxRetries, _ = strconv.Atoi(maxRetryStr)
	post.LastErrorCode, _ = strconv.Atoi(errCodeStr)
	post.CreatedAt = parsePGTime(createdStr)
	post.UpdatedAt = parsePGTime(updatedStr)
	return &post, nil
}

// optionsJSON is the form in which the options of a post or library item are stored; there is always an object.
func optionsJSON(options domain.PlatformOptions) (string, error) {
	if len(options) == 0 {
		return "{}", nil
	}
	raw, err := json.Marshal(options)
	return string(raw), err
}

// readOptions reads what is stored. A value that is no object, which only somebody with access to the database can write,
// counts as none: the platform then refuses this post, and the lists that hold it can still be read.
func readOptions(stored string) domain.PlatformOptions {
	var options domain.PlatformOptions
	_ = json.Unmarshal([]byte(stored), &options)
	return options.Clone()
}

// newPostRun gives a post that is created QUEUED its first run.
func newPostRun(post *domain.Post) {
	post.PublishRun, post.OutcomeUnknown, post.EncryptedPublishHandle = "", false, ""
	if post.Status == domain.PostStatusQueued {
		post.PublishRun = domain.NewRunID()
	}
}

// insertPost writes one prepared aggregate using the given runner (plain DB or transaction).
func insertPost(ctx context.Context, run sqlRunner, post *domain.Post) error {
	if post.MediaURLs == nil {
		post.MediaURLs = []string{}
	}
	mediaJSON, err := json.Marshal(post.MediaURLs)
	if err != nil {
		return err
	}
	options, err := optionsJSON(post.PlatformOptions)
	if err != nil {
		return err
	}
	post.QueueTier = domain.DetermineQueueTier(post.MediaType)
	if post.MaxRetries <= 0 {
		post.MaxRetries = 3
	}
	newPostRun(post)
	query := `
	INSERT INTO posts (
		organization_id, channel_id, channel_group_id, batch_id, content, link_url, media_type, media_urls,
		status, queue_tier, scheduled_at, max_retries, created_by, submitted_by, library_item_id, delete_after_publish, publish_run, platform_options
	) VALUES (
		$1, $2, NULLIF($3, '')::uuid, NULLIF($4, '')::uuid, $5, $6, $7, $8::jsonb,
		$9, $10, $11, $12, $13, NULLIF($14, '')::uuid,
		(SELECT id FROM library_items WHERE id = NULLIF($15, '')::uuid AND organization_id = $1), $16, $17, $18::jsonb
	)
	RETURNING id, created_at::text, updated_at::text, COALESCE(library_item_id::text, '');`

	var createdStr, updatedStr string
	if err := run.QueryRowContext(
		ctx, query,
		post.OrganizationID, post.ChannelID, post.ChannelGroupID, post.BatchID,
		post.Content, post.LinkURL, post.MediaType, string(mediaJSON),
		post.Status, post.QueueTier, post.ScheduledAt, post.MaxRetries, post.CreatedBy, post.SubmittedBy,
		post.LibraryItemID, post.DeleteAfterPublish, post.PublishRun, options,
	).Scan(&post.ID, &createdStr, &updatedStr, &post.LibraryItemID); err != nil {
		return err
	}
	if post.LibraryItemID == "" {
		post.DeleteAfterPublish = false // unknown or foreign library item: stored unlinked
	}
	post.CreatedAt = parsePGTime(createdStr)
	post.UpdatedAt = parsePGTime(updatedStr)
	return insertComments(ctx, run, post.OrganizationID, commentOwnerPost, post.ID, post.Comments)
}

// QueryPosts lists tenant posts filtered by status, channel, batch and scheduled time window.
func (s *PostgresStore) QueryPosts(ctx context.Context, q domain.PostQuery) ([]domain.Post, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	q.Normalize()
	args := []any{TenantFromContext(ctx).OrganizationID}
	where := []string{"p.organization_id = $1"}
	next := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	if len(q.Statuses) > 0 {
		ph := make([]string, 0, len(q.Statuses))
		for _, st := range q.Statuses {
			ph = append(ph, next(st))
		}
		where = append(where, "p.status IN ("+strings.Join(ph, ", ")+")")
	}
	if len(q.ChannelIDs) > 0 {
		ph := make([]string, 0, len(q.ChannelIDs))
		for _, id := range q.ChannelIDs {
			if isUUID(id) {
				ph = append(ph, next(id)+"::uuid")
			}
		}
		if len(ph) == 0 {
			return nil, nil // every requested channel id is malformed: nothing can match
		}
		where = append(where, "p.channel_id IN ("+strings.Join(ph, ", ")+")")
	}
	if q.BatchID != "" {
		if !isUUID(q.BatchID) {
			return nil, nil
		}
		where = append(where, "p.batch_id = "+next(q.BatchID)+"::uuid")
	}
	if q.From != nil {
		where = append(where, "p.scheduled_at >= "+next(q.From.UTC()))
	}
	if q.To != nil {
		where = append(where, "p.scheduled_at < "+next(q.To.UTC()))
	}
	order := "DESC"
	if q.Ascending {
		order = "ASC"
	}
	query := "SELECT " + postSelectColumns + postSelectFrom +
		" WHERE " + strings.Join(where, " AND ") +
		" ORDER BY p.scheduled_at " + order + ", p.created_at " + order + ", p.id ASC" +
		" LIMIT " + next(q.Limit) + " OFFSET " + next(q.Offset) + ";"

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var list []domain.Post
	for rows.Next() {
		post, err := scanPost(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, *post)
	}
	return list, rows.Err()
}

// commitCreated commits the creation of posts, of which first is one. When the answer to the commit is lost but the post
// is there, it is created: told of an error, a person would create it again, and recovery publishes the first one.
func (s *PostgresStore) commitCreated(ctx context.Context, tx *sql.Tx, first *domain.Post) error {
	err := tx.Commit()
	if err == nil {
		return nil
	}
	if _, readErr := s.GetPostByID(ctx, first.ID); readErr == nil {
		return nil
	}
	return err
}

// CreatePostsBatch inserts an optional batch record and all posts in one transaction (all-or-nothing).
func (s *PostgresStore) CreatePostsBatch(ctx context.Context, batch *domain.PostBatch, posts []*domain.Post) ([]*domain.Post, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	if len(posts) == 0 {
		return nil, errors.New("no posts to create")
	}
	tc := TenantFromContext(ctx)
	if batch != nil && batch.OrganizationID != "" && batch.OrganizationID != tc.OrganizationID {
		return nil, errors.New("organization mismatch")
	}
	channels := make(map[string]*domain.Channel)
	for _, post := range posts {
		if post.OrganizationID != "" && post.OrganizationID != tc.OrganizationID {
			return nil, errors.New("organization mismatch")
		}
		if _, ok := channels[post.ChannelID]; !ok {
			ch, err := s.GetChannelByID(ctx, post.ChannelID)
			if err != nil {
				return nil, err
			}
			channels[post.ChannelID] = ch
		}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	if batch != nil {
		if batch.ID == "" {
			batch.ID = newUUID()
		}
		batch.OrganizationID = tc.OrganizationID
		if batch.Kind == "" {
			batch.Kind = domain.PostBatchKindBulk
		}
		if batch.CreatedBy == "" {
			batch.CreatedBy = tc.UserID
		}
		batch.ItemCount = len(posts)
		planJSON := ""
		if batch.Plan != nil {
			raw, err := json.Marshal(batch.Plan)
			if err != nil {
				return nil, err
			}
			planJSON = string(raw)
		}
		var createdStr string
		if err := tx.QueryRowContext(ctx, `
		INSERT INTO post_batches (id, organization_id, name, kind, schedule_plan, item_count, created_by)
		VALUES ($1::uuid, $2, $3, $4, NULLIF($5, '')::jsonb, $6, $7)
		RETURNING created_at::text;`, batch.ID, batch.OrganizationID, batch.Name, batch.Kind, planJSON, batch.ItemCount, batch.CreatedBy).Scan(&createdStr); err != nil {
			return nil, err
		}
		batch.CreatedAt = parsePGTime(createdStr)
	}

	for _, post := range posts {
		if post.OrganizationID == "" {
			post.OrganizationID = tc.OrganizationID
		}
		if post.CreatedBy == "" {
			post.CreatedBy = tc.UserID
		}
		if batch != nil {
			post.BatchID = batch.ID
			post.BatchName = batch.Name
		}
		if err := s.lockOwnedMedia(ctx, tx, post.MediaURLs); err != nil {
			return nil, err
		}
		if err := insertPost(ctx, tx, post); err != nil {
			return nil, err
		}
		enrichPostChannel(post, channels[post.ChannelID])
	}
	if err := s.commitCreated(ctx, tx, posts[0]); err != nil {
		return nil, err
	}
	return posts, nil
}

// UpdatePost applies a patch to an editable post with a compare-and-set on its status and run id, so a post that was
// queued, published or edited since it was read is refused.
func (s *PostgresStore) UpdatePost(ctx context.Context, postID string, patch domain.PostPatch) (*domain.Post, error) {
	post, err := s.GetPostByID(ctx, postID)
	if err != nil {
		return nil, err
	}
	prevStatus, prevRun := post.Status, post.PublishRun
	if err := post.ApplyPatch(patch, time.Now().UTC()); err != nil {
		return nil, err
	}
	mediaJSON, err := json.Marshal(post.MediaURLs)
	if err != nil {
		return nil, err
	}
	options, err := optionsJSON(post.PlatformOptions)
	if err != nil {
		return nil, err
	}
	clearReview := 0
	if patch.RequireReview {
		clearReview = 1
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if patch.MediaURLs != nil {
		if err := s.lockOwnedMedia(ctx, tx, post.MediaURLs); err != nil {
			return nil, err
		}
	}
	orgID := TenantFromContext(ctx).OrganizationID
	res, err := tx.ExecContext(ctx, `
	UPDATE posts SET content = $1, link_url = $2, media_type = $3, media_urls = $4::jsonb, queue_tier = $5,
	       scheduled_at = $6, status = $7, retry_count = $8,
	       next_retry_at = CASE WHEN $7 = 'FAILED' THEN next_retry_at ELSE NULL END,
	       last_error_code = $9, last_error_message = $10,
	       reviewed_by = CASE WHEN $14 = 1 THEN NULL ELSE reviewed_by END,
	       reviewed_at = CASE WHEN $14 = 1 THEN NULL ELSE reviewed_at END,
	       rejection_note = CASE WHEN $14 = 1 THEN '' ELSE rejection_note END,
	       submitted_by = CASE WHEN $14 = 1 AND NULLIF($15, '') IS NOT NULL THEN NULLIF($15, '')::uuid ELSE submitted_by END,
	       publish_run = $16, platform_options = $18::jsonb, updated_at = NOW()
	WHERE id = $11::uuid AND organization_id = $12 AND status = $13 AND publish_run = $17 AND NOT outcome_unknown AND encrypted_publish_handle = '';`,
		post.Content, post.LinkURL, post.MediaType, string(mediaJSON), post.QueueTier,
		post.ScheduledAt, post.Status, post.RetryCount, post.LastErrorCode, post.LastErrorMessage,
		postID, orgID, prevStatus, clearReview, submittedBy(patch), domain.NewRunID(), prevRun, options)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, domain.ErrPostNotEditable
	}
	// The status-guarded UPDATE above holds the row lock, so the worker cannot claim the post in between.
	var comments []domain.PostComment
	if patch.Comments != nil {
		if _, err := tx.ExecContext(ctx, "DELETE FROM post_comments WHERE post_id = $1::uuid AND organization_id = $2", postID, orgID); err != nil {
			return nil, err
		}
		comments = commentsFromDrafts(*patch.Comments)
		if err := insertComments(ctx, tx, orgID, commentOwnerPost, postID, comments); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	updated, err := s.GetPostByID(ctx, postID)
	if err != nil {
		return nil, err
	}
	if patch.Comments != nil {
		updated.Comments = comments
	}
	return updated, nil
}

// submittedBy returns the re-attribution id only when it is a well-formed uuid (the column is uuid-typed).
func submittedBy(patch domain.PostPatch) string {
	if patch.RequireReview && isUUID(patch.SubmittedBy) {
		return patch.SubmittedBy
	}
	return ""
}

// GetPostBatch returns a tenant-scoped batch record.
func (s *PostgresStore) GetPostBatch(ctx context.Context, id string) (*domain.PostBatch, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	if !isUUID(id) {
		return nil, errors.New("batch not found")
	}
	var b domain.PostBatch
	var planStr, countStr, createdStr string
	err := s.db.QueryRowContext(ctx, `
	SELECT id::text, organization_id::text, name, kind, COALESCE(schedule_plan::text, ''), item_count::text, created_by, created_at::text
	FROM post_batches WHERE id = $1::uuid AND organization_id = $2;`, id, TenantFromContext(ctx).OrganizationID).
		Scan(&b.ID, &b.OrganizationID, &b.Name, &b.Kind, &planStr, &countStr, &b.CreatedBy, &createdStr)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, errors.New("batch not found")
		}
		return nil, err
	}
	if planStr != "" {
		var plan domain.SchedulePlan
		if json.Unmarshal([]byte(planStr), &plan) == nil {
			b.Plan = &plan
		}
	}
	b.ItemCount, _ = strconv.Atoi(countStr)
	b.CreatedAt = parsePGTime(createdStr)
	return &b, nil
}

// ----------------------------------------------------------------------------
// InMemoryStore parity
// ----------------------------------------------------------------------------

func (m *InMemoryStore) enrichPost(p *domain.Post) domain.Post {
	cp := *p
	cp.Comments = nil // comments are loaded on demand, like PostgreSQL
	if ch, exists := m.channels[cp.ChannelID]; exists {
		cp.ChannelName = ch.Name
		cp.Platform = ch.Platform
		cp.ExternalChannelID = ch.ExternalID
	}
	if cp.BatchID != "" {
		if b, ok := m.batches[cp.BatchID]; ok {
			cp.BatchName = b.Name
		}
	}
	if cp.MediaURLs == nil {
		cp.MediaURLs = []string{}
	}
	cp.PlatformOptions = cp.PlatformOptions.Clone()
	return cp
}

// insertPostLocked stores a prepared aggregate; the caller holds m.mu.
func (m *InMemoryStore) insertPostLocked(post *domain.Post, tc *domain.TenantContext, now time.Time) (*domain.Post, error) {
	if post.OrganizationID == "" {
		post.OrganizationID = tc.OrganizationID
	}
	if post.CreatedBy == "" {
		post.CreatedBy = tc.UserID
	}
	if post.ID != "" {
		if _, exists := m.posts[post.ID]; exists {
			return nil, errors.New("entity ID already exists")
		}
	} else {
		post.ID = newUUID()
	}
	if err := m.missingOwnedMediaLocked(post.MediaURLs); err != nil {
		return nil, err
	}
	post.QueueTier = domain.DetermineQueueTier(post.MediaType)
	if post.MaxRetries <= 0 {
		post.MaxRetries = 3
	}
	if post.MediaURLs == nil {
		post.MediaURLs = []string{}
	}
	newPostRun(post)
	if post.LibraryItemID != "" { // same rule as PostgreSQL: an unknown or foreign library item is stored unlinked
		if item, ok := m.library[post.LibraryItemID]; !ok || item.OrganizationID != post.OrganizationID {
			post.LibraryItemID, post.DeleteAfterPublish = "", false
		}
	}
	post.CreatedAt = now
	post.UpdatedAt = now
	comments, err := m.buildCommentsLocked(post.OrganizationID, commentOwnerPost, post.ID, post.Comments, now)
	if err != nil {
		return nil, err
	}
	post.Comments = comments
	stored := *post
	stored.Comments = append([]domain.PostComment(nil), comments...)
	stored.PlatformOptions = post.PlatformOptions.Clone()
	m.posts[stored.ID] = &stored
	enriched := m.enrichPost(&stored)
	*post = enriched
	post.Comments = comments
	return post, nil
}

// QueryPosts lists tenant posts filtered by status, channel, batch and scheduled window.
func (m *InMemoryStore) QueryPosts(ctx context.Context, q domain.PostQuery) ([]domain.Post, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	q.Normalize()
	m.mu.RLock()
	defer m.mu.RUnlock()

	orgID := TenantFromContext(ctx).OrganizationID
	var list []domain.Post
	for _, p := range m.posts {
		if p.OrganizationID != orgID || !q.Matches(p) {
			continue
		}
		list = append(list, m.enrichPost(p))
	}
	sort.SliceStable(list, func(i, j int) bool {
		a, b := list[i], list[j]
		if a.ScheduledAt.Equal(b.ScheduledAt) {
			if a.CreatedAt.Equal(b.CreatedAt) {
				return a.ID < b.ID
			}
			if q.Ascending {
				return a.CreatedAt.Before(b.CreatedAt)
			}
			return a.CreatedAt.After(b.CreatedAt)
		}
		if q.Ascending {
			return a.ScheduledAt.Before(b.ScheduledAt)
		}
		return a.ScheduledAt.After(b.ScheduledAt)
	})
	if q.Offset >= len(list) {
		return nil, nil
	}
	list = list[q.Offset:]
	if len(list) > q.Limit {
		list = list[:q.Limit]
	}
	return list, nil
}

// CreatePostsBatch stores an optional batch and all posts atomically under one lock.
func (m *InMemoryStore) CreatePostsBatch(ctx context.Context, batch *domain.PostBatch, posts []*domain.Post) ([]*domain.Post, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	if len(posts) == 0 {
		return nil, errors.New("no posts to create")
	}
	tc := TenantFromContext(ctx)
	if batch != nil && batch.OrganizationID != "" && batch.OrganizationID != tc.OrganizationID {
		return nil, errors.New("organization mismatch")
	}
	seenChannel := make(map[string]bool)
	for _, post := range posts {
		if post.OrganizationID != "" && post.OrganizationID != tc.OrganizationID {
			return nil, errors.New("organization mismatch")
		}
		if !seenChannel[post.ChannelID] {
			if _, err := m.GetChannelByID(ctx, post.ChannelID); err != nil {
				return nil, err
			}
			seenChannel[post.ChannelID] = true
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	incoming := make(map[string]bool, len(posts))
	for _, post := range posts {
		if post.ID != "" {
			if _, exists := m.posts[post.ID]; exists || incoming[post.ID] {
				return nil, errors.New("entity ID already exists")
			}
			incoming[post.ID] = true
		}
		// Checked before anything is stored, so a dead URL leaves no partial batch (like the transaction).
		if err := m.missingOwnedMediaLocked(post.MediaURLs); err != nil {
			return nil, err
		}
	}
	now := time.Now().UTC()
	if batch != nil {
		if batch.ID == "" {
			batch.ID = newUUID()
		}
		batch.OrganizationID = tc.OrganizationID
		if batch.Kind == "" {
			batch.Kind = domain.PostBatchKindBulk
		}
		if batch.CreatedBy == "" {
			batch.CreatedBy = tc.UserID
		}
		batch.ItemCount = len(posts)
		batch.CreatedAt = now
		stored := *batch
		if batch.Plan != nil {
			plan := *batch.Plan
			stored.Plan = &plan
		}
		m.batches[stored.ID] = &stored
	}
	for _, post := range posts {
		if batch != nil {
			post.BatchID = batch.ID
		}
		if _, err := m.insertPostLocked(post, tc, now); err != nil {
			return nil, err
		}
	}
	return posts, nil
}

// UpdatePost applies a patch to an editable post.
func (m *InMemoryStore) UpdatePost(ctx context.Context, postID string, patch domain.PostPatch) (*domain.Post, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	p, ok := m.posts[postID]
	if !ok || p.OrganizationID != TenantFromContext(ctx).OrganizationID {
		return nil, errors.New("post not found")
	}
	updated := *p
	updated.MediaURLs = append([]string{}, p.MediaURLs...)
	if err := updated.ApplyPatch(patch, time.Now().UTC()); err != nil {
		return nil, err
	}
	updated.PublishRun = domain.NewRunID()
	if patch.MediaURLs != nil {
		if err := m.missingOwnedMediaLocked(updated.MediaURLs); err != nil {
			return nil, err
		}
	}
	if patch.Comments != nil { // a bad asset leaves the post unchanged, like the PostgreSQL transaction
		comments, err := m.buildCommentsLocked(p.OrganizationID, commentOwnerPost, postID, commentsFromDrafts(*patch.Comments), time.Now().UTC())
		if err != nil {
			return nil, err
		}
		updated.Comments = comments
	}
	m.posts[postID] = &updated
	enriched := m.enrichPost(&updated)
	if patch.Comments != nil {
		enriched.Comments = cloneComments(updated.Comments)
	}
	return &enriched, nil
}

// GetPostBatch returns a tenant-scoped batch record.
func (m *InMemoryStore) GetPostBatch(ctx context.Context, id string) (*domain.PostBatch, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	b, ok := m.batches[id]
	if !ok || b.OrganizationID != TenantFromContext(ctx).OrganizationID {
		return nil, errors.New("batch not found")
	}
	cp := *b
	if b.Plan != nil {
		plan := *b.Plan
		cp.Plan = &plan
	}
	return &cp, nil
}

// commentOwner names the post_comments column that owns a comment (exactly one is set per row).
type commentOwner string

const (
	commentOwnerPost    commentOwner = "post_id"
	commentOwnerLibrary commentOwner = "library_item_id"
)

// insertComments writes comments (and their attachments) for one owner, in order. A referenced media
// asset must belong to the same organization: a foreign or unknown id inserts no row and fails.
func insertComments(ctx context.Context, run sqlRunner, orgID string, owner commentOwner, ownerID string, comments []domain.PostComment) error {
	for i := range comments {
		c := &comments[i]
		c.OrganizationID, c.Position, c.Status = orgID, i+1, domain.CommentPending
		if owner == commentOwnerPost {
			c.PostID = ownerID
		} else {
			c.LibraryItemID = ownerID
		}
		var at string
		if err := run.QueryRowContext(ctx, `INSERT INTO post_comments (organization_id, `+string(owner)+`, position, content, status)
			VALUES ($1, $2::uuid, $3, $4, $5) RETURNING id, created_at::text;`,
			orgID, ownerID, c.Position, c.Content, c.Status).Scan(&c.ID, &at); err != nil {
			return err
		}
		c.CreatedAt = parsePGTime(at)
		for j := range c.Attachments {
			a := &c.Attachments[j]
			a.Position = j + 1
			if err := run.QueryRowContext(ctx, `WITH m AS (
					SELECT id, public_url, mime_type FROM media_assets WHERE id = $3::uuid AND organization_id = $1 FOR SHARE
				), ins AS (
					INSERT INTO comment_attachments (organization_id, comment_id, media_asset_id, position)
					SELECT $1, $2::uuid, m.id, $4 FROM m RETURNING id
				)
				SELECT ins.id, m.public_url, m.mime_type FROM ins CROSS JOIN m;`, orgID, c.ID, a.MediaAssetID, a.Position).Scan(&a.ID, &a.URL, &a.MimeType); err != nil {
				return fmt.Errorf("comment attachment: media asset not found: %w", err)
			}
		}
	}
	return nil
}

// ListPostComments returns the comments of one post in posting order (tenant scoped).
func (s *PostgresStore) ListPostComments(ctx context.Context, postID string) ([]domain.PostComment, error) {
	return s.listComments(ctx, commentOwnerPost, postID)
}

// ListLibraryItemComments returns the comment templates of one library item in order (tenant scoped).
func (s *PostgresStore) ListLibraryItemComments(ctx context.Context, itemID string) ([]domain.PostComment, error) {
	return s.listComments(ctx, commentOwnerLibrary, itemID)
}

func (s *PostgresStore) listComments(ctx context.Context, owner commentOwner, ownerID string) ([]domain.PostComment, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	if !isUUID(ownerID) {
		return []domain.PostComment{}, nil
	}
	orgID := TenantFromContext(ctx).OrganizationID
	rows, err := s.db.QueryContext(ctx, `SELECT id, position, content, status, external_comment_id, error_message, COALESCE(posted_at::text, ''), created_at::text
		FROM post_comments WHERE `+string(owner)+` = $1::uuid AND organization_id = $2 ORDER BY position;`, ownerID, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []domain.PostComment{}
	for rows.Next() {
		var c domain.PostComment
		var postedStr, createdStr string
		if err := rows.Scan(&c.ID, &c.Position, &c.Content, &c.Status, &c.ExternalCommentID, &c.Error, &postedStr, &createdStr); err != nil {
			return nil, err
		}
		if postedStr != "" {
			t := parsePGTime(postedStr)
			c.PostedAt = &t
		}
		c.OrganizationID, c.CreatedAt = orgID, parsePGTime(createdStr)
		if owner == commentOwnerPost {
			c.PostID = ownerID
		} else {
			c.LibraryItemID = ownerID
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	return s.loadCommentAttachments(ctx, owner, ownerID, out)
}

// loadCommentAttachments fills each comment's attachments from comment_attachments joined to media_assets.
func (s *PostgresStore) loadCommentAttachments(ctx context.Context, owner commentOwner, ownerID string, comments []domain.PostComment) ([]domain.PostComment, error) {
	if len(comments) == 0 {
		return comments, nil
	}
	// LEFT JOIN: once a comment is posted its asset may be deleted (media_asset_id is then NULL).
	rows, err := s.db.QueryContext(ctx, `SELECT a.comment_id::text, a.id, COALESCE(a.media_asset_id::text, ''), a.position, COALESCE(m.public_url, ''), COALESCE(m.mime_type, '')
		FROM comment_attachments a LEFT JOIN media_assets m ON m.id = a.media_asset_id AND m.organization_id = a.organization_id
		WHERE a.organization_id = $1 AND a.comment_id IN (SELECT id FROM post_comments WHERE `+string(owner)+` = $2::uuid AND organization_id = $1)
		ORDER BY a.position;`, TenantFromContext(ctx).OrganizationID, ownerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byComment := map[string]int{}
	for i, c := range comments {
		byComment[c.ID] = i
	}
	for rows.Next() {
		var commentID string
		var a domain.CommentAttachment
		if err := rows.Scan(&commentID, &a.ID, &a.MediaAssetID, &a.Position, &a.URL, &a.MimeType); err != nil {
			return nil, err
		}
		if i, ok := byComment[commentID]; ok {
			comments[i].Attachments = append(comments[i].Attachments, a)
		}
	}
	return comments, rows.Err()
}

// GetMediaAsset returns one media asset of the current organization.
func (s *PostgresStore) GetMediaAsset(ctx context.Context, id string) (*domain.MediaAsset, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	if !isUUID(id) {
		return nil, errors.New("media asset not found")
	}
	var a domain.MediaAsset
	var createdStr string
	err := s.db.QueryRowContext(ctx, `SELECT id::text, organization_id::text, file_name, storage_key, public_url, mime_type, file_size_bytes, duration_seconds, created_at::text
		FROM media_assets WHERE id = $1::uuid AND organization_id = $2;`, id, TenantFromContext(ctx).OrganizationID).
		Scan(&a.ID, &a.OrganizationID, &a.FileName, &a.StorageKey, &a.PublicURL, &a.MimeType, &a.FileSizeBytes, &a.DurationSeconds, &createdStr)
	if err != nil {
		return nil, errors.New("media asset not found")
	}
	a.CreatedAt = parsePGTime(createdStr)
	return &a, nil
}

// GetMediaAsset is the in-memory twin of the PostgreSQL implementation.
func (m *InMemoryStore) GetMediaAsset(ctx context.Context, id string) (*domain.MediaAsset, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	a, ok := m.media[id]
	if !ok || a.OrganizationID != TenantFromContext(ctx).OrganizationID {
		return nil, errors.New("media asset not found")
	}
	cp := *a
	return &cp, nil
}

// SetPostCommentResult records the outcome of one comment without touching posts.status.
func (s *PostgresStore) SetPostCommentResult(ctx context.Context, commentID, status, externalID, errMsg string) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	if !isUUID(commentID) {
		return errors.New("comment not found")
	}
	res, err := s.db.ExecContext(ctx, `UPDATE post_comments SET status = $1, external_comment_id = $2, error_message = $3,
		posted_at = CASE WHEN $1 = 'POSTED' THEN NOW() ELSE NULL END, updated_at = NOW()
		WHERE id = $4::uuid AND organization_id = $5;`, status, externalID, errMsg, commentID, TenantFromContext(ctx).OrganizationID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("comment not found")
	}
	return nil
}

// ClaimFailedComment moves a FAILED comment back to PENDING; the conditional UPDATE lets only one
// concurrent manual retry post it.
func (s *PostgresStore) ClaimFailedComment(ctx context.Context, commentID string) (bool, error) {
	if err := requireOrganization(ctx); err != nil {
		return false, err
	}
	if !isUUID(commentID) {
		return false, nil
	}
	res, err := s.db.ExecContext(ctx, `UPDATE post_comments SET status = 'PENDING', error_message = '', updated_at = NOW()
		WHERE id = $1::uuid AND organization_id = $2 AND status = 'FAILED';`, commentID, TenantFromContext(ctx).OrganizationID)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// ClaimFailedComment is the in-memory twin of the PostgreSQL implementation.
func (m *InMemoryStore) ClaimFailedComment(ctx context.Context, commentID string) (bool, error) {
	if err := requireOrganization(ctx); err != nil {
		return false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	orgID := TenantFromContext(ctx).OrganizationID
	for _, p := range m.posts {
		if p.OrganizationID != orgID {
			continue
		}
		for i := range p.Comments {
			if c := &p.Comments[i]; c.ID == commentID {
				if c.Status != domain.CommentFailed {
					return false, nil
				}
				c.Status, c.Error = domain.CommentPending, ""
				return true, nil
			}
		}
	}
	return false, nil
}

// ListPostComments is the in-memory twin of the PostgreSQL implementation.
func (m *InMemoryStore) ListPostComments(ctx context.Context, postID string) ([]domain.PostComment, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	p, ok := m.posts[postID]
	if !ok || p.OrganizationID != TenantFromContext(ctx).OrganizationID {
		return []domain.PostComment{}, nil
	}
	return cloneComments(p.Comments), nil
}

// ListLibraryItemComments is the in-memory twin of the PostgreSQL implementation.
func (m *InMemoryStore) ListLibraryItemComments(ctx context.Context, itemID string) ([]domain.PostComment, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	item, ok := m.library[itemID]
	if !ok || item.OrganizationID != TenantFromContext(ctx).OrganizationID {
		return []domain.PostComment{}, nil
	}
	return cloneComments(m.libraryComments[itemID]), nil
}

// buildCommentsLocked mirrors insertComments: ids, order, PENDING status and same-tenant media assets.
func (m *InMemoryStore) buildCommentsLocked(orgID string, owner commentOwner, ownerID string, in []domain.PostComment, now time.Time) ([]domain.PostComment, error) {
	out := make([]domain.PostComment, len(in))
	for i, c := range in {
		out[i] = domain.PostComment{ID: newUUID(), OrganizationID: orgID, Position: i + 1, Content: c.Content, Status: domain.CommentPending, CreatedAt: now}
		if owner == commentOwnerPost {
			out[i].PostID = ownerID
		} else {
			out[i].LibraryItemID = ownerID
		}
		for j, a := range c.Attachments {
			asset, ok := m.media[a.MediaAssetID]
			if !ok || asset.OrganizationID != orgID { // same rule as PostgreSQL
				return nil, errors.New("comment attachment: media asset not found")
			}
			out[i].Attachments = append(out[i].Attachments, domain.CommentAttachment{ID: newUUID(), MediaAssetID: a.MediaAssetID, Position: j + 1, URL: asset.PublicURL, MimeType: asset.MimeType})
		}
	}
	return out, nil
}

func cloneComments(in []domain.PostComment) []domain.PostComment {
	out := append([]domain.PostComment{}, in...)
	for i := range out {
		out[i].Attachments = append([]domain.CommentAttachment(nil), out[i].Attachments...)
	}
	return out
}

// SetPostCommentResult is the in-memory twin of the PostgreSQL implementation.
func (m *InMemoryStore) SetPostCommentResult(ctx context.Context, commentID, status, externalID, errMsg string) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	orgID := TenantFromContext(ctx).OrganizationID
	for _, p := range m.posts {
		if p.OrganizationID != orgID {
			continue
		}
		for i := range p.Comments {
			if p.Comments[i].ID == commentID {
				c := &p.Comments[i]
				c.Status, c.ExternalCommentID, c.Error, c.PostedAt = status, externalID, errMsg, nil
				if status == domain.CommentPosted {
					now := time.Now().UTC()
					c.PostedAt = &now
				}
				return nil
			}
		}
	}
	return errors.New("comment not found")
}
