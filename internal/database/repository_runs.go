package database

import (
	"context"
	"database/sql"
	"sort"
	"strconv"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// Writes on posts in flight (see domain/run.go). Each is one UPDATE with workspace, status and run id in its WHERE
// clause. When it changes nothing the row is read back: the caller's own new id there means that the write happened
// before and only its answer was lost, which is why the ids are made by the caller and not by the database.

const (
	// postLockTimeout bounds the wait for a row or for a migration's table lock.
	postLockTimeout = 5 * time.Second
	// recoveryBatch bounds one recovery transaction. The rest follows a minute later.
	recoveryBatch = 100
)

// updatePost runs one UPDATE in a transaction, so the driver does not repeat it, with a bounded wait for locks.
func (s *PostgresStore) updatePost(ctx context.Context, query string, args ...any) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if err := setLockTimeout(ctx, tx, postLockTimeout); err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return n, tx.Commit()
}

// postInRun returns the post if it has the given status and run id.
func (s *PostgresStore) postInRun(ctx context.Context, postID, status, run string) (*domain.Post, error) {
	post, err := s.GetPostByID(ctx, postID)
	if err != nil {
		return nil, err
	}
	if post.Status != status || post.PublishRun != run {
		return nil, domain.ErrRunConflict
	}
	return post, nil
}

// QueuePost makes a SCHEDULED or FAILED post due now and QUEUED in a new run, for its next job. from is the run id the
// caller has read: a post that was changed since is refused.
func (s *PostgresStore) QueuePost(ctx context.Context, postID, from string, at time.Time) (*domain.Post, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	if !isUUID(postID) {
		return nil, domain.ErrPostNotFound
	}
	run := domain.NewRunID()
	if _, err := s.updatePost(ctx, `UPDATE posts SET status = 'QUEUED', publish_run = $1, scheduled_at = $2, updated_at = NOW()
		WHERE id = $3::uuid AND organization_id = $4 AND status IN ('SCHEDULED', 'FAILED') AND publish_run = $5`,
		run, at, postID, TenantFromContext(ctx).OrganizationID, from); err != nil {
		return nil, err
	}
	return s.postInRun(ctx, postID, domain.PostStatusQueued, run)
}

// StartPost starts the run a post is queued in and returns the post as it will be published. queued is the run id the
// post was queued with, run the new one; repeating the call with the same ids is safe.
func (s *PostgresStore) StartPost(ctx context.Context, postID, queued, run string) (*domain.Post, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	if run == "" || !isUUID(postID) {
		return nil, domain.ErrPostNotFound
	}
	if _, err := s.updatePost(ctx, `UPDATE posts SET status = 'PROCESSING', publish_run = $1, updated_at = NOW()
		WHERE id = $2::uuid AND organization_id = $3 AND status = 'QUEUED' AND publish_run = $4`,
		run, postID, TenantFromContext(ctx).OrganizationID, queued); err != nil {
		return nil, err
	}
	return s.postInRun(ctx, postID, domain.PostStatusProcessing, run)
}

// RenewRun is the sign of life of the holder of a run. ErrRunConflict: the post is no longer its own.
func (s *PostgresStore) RenewRun(ctx context.Context, postID, run string) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	if run == "" || !isUUID(postID) {
		return domain.ErrRunConflict
	}
	n, err := s.updatePost(ctx, `UPDATE posts SET updated_at = NOW()
		WHERE id = $1::uuid AND organization_id = $2 AND status = 'PROCESSING' AND publish_run = $3`, postID, TenantFromContext(ctx).OrganizationID, run)
	if err == nil && n == 0 {
		return domain.ErrRunConflict
	}
	return err
}

// MarkPostFailedOrRetry ends the run of a QUEUED post (its job could not be pushed) or of a PROCESSING one.
func (s *PostgresStore) MarkPostFailedOrRetry(ctx context.Context, postID, run string, end domain.RunFailure) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	if run == "" || !isUUID(postID) {
		return domain.ErrRunConflict
	}
	if end.NewRun == "" {
		end.NewRun = domain.NewRunID()
	}
	n, err := s.updatePost(ctx, `UPDATE posts SET status = 'FAILED', publish_run = $1, retry_count = $2, next_retry_at = $3,
			last_error_code = $4, last_error_message = $5, outcome_unknown = outcome_unknown OR $6::boolean, updated_at = NOW()
		WHERE id = $7::uuid AND organization_id = $8 AND status IN ('QUEUED', 'PROCESSING') AND publish_run = $9`,
		end.NewRun, end.RetryCount, end.NextRetryAt, end.Code, end.Message, end.OutcomeUnknown, postID, TenantFromContext(ctx).OrganizationID, run)
	if err != nil || n == 1 {
		return err
	}
	_, err = s.postInRun(ctx, postID, domain.PostStatusFailed, end.NewRun)
	return err
}

// RecoverRuns takes over the abandoned posts of one workspace: it ends runs without a sign of life and posts that are
// far too late, and renews QUEUED posts whose job must be pushed again. It returns every post it has changed; the caller
// pushes the jobs and sends the alerts, after the transaction.
func (s *PostgresStore) RecoverRuns(ctx context.Context, ages domain.RecoveryAges) ([]domain.RecoveredPost, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	orgID := TenantFromContext(ctx).OrganizationID
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := setLockTimeout(ctx, tx, postLockTimeout); err != nil {
		return nil, err
	}
	const (
		older = "updated_at < NOW() - $2::double precision * INTERVAL '1 second'"
		dueAt = "GREATEST(scheduled_at, next_retry_at, reviewed_at)"
		late  = "NOW() - $3::double precision * INTERVAL '1 second'"
	)
	var recovered []domain.RecoveredPost
	for _, step := range []struct {
		action domain.RecoveryAction
		where  string
		set    string
		args   []any
	}{
		{domain.RecoveredCut, "status = 'PROCESSING' AND " + older,
			`status = 'FAILED', publish_run = gen_random_uuid()::text, retry_count = p.retry_count + 1, next_retry_at = NULL,
			 last_error_code = 0, last_error_message = $3, outcome_unknown = TRUE`,
			[]any{ages.Running.Seconds(), domain.RecoveredCutMessage}},
		{domain.RecoveredLate, "status = 'QUEUED' AND " + older + " AND " + dueAt + " < " + late,
			`status = 'FAILED', publish_run = gen_random_uuid()::text, next_retry_at = NULL,
			 last_error_code = 0, last_error_message = CASE WHEN p.outcome_unknown THEN $5 ELSE $4 END`,
			[]any{ages.Queued.Seconds(), ages.TooLate.Seconds(), domain.RecoveredLateMessage, domain.RecoveredLateUnknownMessage}},
		{domain.RecoveredQueued, "status = 'QUEUED' AND " + older + " AND " + dueAt + " >= " + late,
			`publish_run = p.publish_run`,
			[]any{ages.Queued.Seconds(), ages.TooLate.Seconds()}},
	} {
		posts, err := recoverStep(ctx, tx, orgID, step.where, step.set, step.args)
		if err != nil {
			return nil, err
		}
		for _, p := range posts {
			recovered = append(recovered, domain.RecoveredPost{Action: step.action, Post: p})
		}
	}
	if len(recovered) == 0 {
		return nil, nil
	}
	if err := tx.Commit(); err != nil {
		// The answer may be lost and the rows changed all the same. Their new run ids tell: without this check the posts
		// that ended would end without an alert.
		return s.committedOf(ctx, recovered, err)
	}
	return recovered, nil
}

func recoverStep(ctx context.Context, tx *sql.Tx, orgID, where, set string, args []any) ([]domain.Post, error) {
	rows, err := tx.QueryContext(ctx, `WITH abandoned AS (
			SELECT id FROM posts WHERE organization_id = $1 AND `+where+`
			ORDER BY updated_at LIMIT `+strconv.Itoa(recoveryBatch)+` FOR UPDATE SKIP LOCKED
		)
		UPDATE posts p SET `+set+`, updated_at = NOW()
		FROM abandoned WHERE p.id = abandoned.id AND p.organization_id = $1
		RETURNING p.id::text, p.channel_id::text, p.queue_tier, p.status, p.retry_count::text, p.max_retries::text, p.publish_run, p.outcome_unknown::text`,
		append([]any{orgID}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var posts []domain.Post
	for rows.Next() {
		p := domain.Post{OrganizationID: orgID}
		var retries, maxRetries, unknown string
		if err := rows.Scan(&p.ID, &p.ChannelID, &p.QueueTier, &p.Status, &retries, &maxRetries, &p.PublishRun, &unknown); err != nil {
			return nil, err
		}
		p.RetryCount, _ = strconv.Atoi(retries)
		p.MaxRetries, _ = strconv.Atoi(maxRetries)
		p.OutcomeUnknown = pgBool(unknown)
		posts = append(posts, p)
	}
	return posts, rows.Err()
}

// committedOf returns the posts whose change is in the database although the commit failed with cause.
func (s *PostgresStore) committedOf(ctx context.Context, recovered []domain.RecoveredPost, cause error) ([]domain.RecoveredPost, error) {
	var kept []domain.RecoveredPost
	for _, r := range recovered {
		if _, err := s.postInRun(ctx, r.Post.ID, r.Post.Status, r.Post.PublishRun); err == nil {
			kept = append(kept, r)
		}
	}
	return kept, cause
}

func pgBool(raw string) bool { return raw == "true" || raw == "t" }

// ----------------------------------------------------------------------------------------------------------------
// In-memory store
// ----------------------------------------------------------------------------------------------------------------

// ownPostLocked returns the stored post of the caller's workspace; the caller holds m.mu.
func (m *InMemoryStore) ownPostLocked(ctx context.Context, postID string) (*domain.Post, error) {
	p, ok := m.posts[postID]
	if !ok || p.OrganizationID != TenantFromContext(ctx).OrganizationID {
		return nil, domain.ErrPostNotFound
	}
	return p, nil
}

func (m *InMemoryStore) QueuePost(ctx context.Context, postID, from string, at time.Time) (*domain.Post, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	p, err := m.ownPostLocked(ctx, postID)
	if err != nil {
		return nil, err
	}
	if (p.Status != domain.PostStatusScheduled && p.Status != domain.PostStatusFailed) || p.PublishRun != from {
		return nil, domain.ErrRunConflict
	}
	p.Status, p.PublishRun, p.ScheduledAt, p.UpdatedAt = domain.PostStatusQueued, domain.NewRunID(), at.UTC(), time.Now().UTC()
	cp := m.enrichPost(p)
	return &cp, nil
}

func (m *InMemoryStore) StartPost(ctx context.Context, postID, queued, run string) (*domain.Post, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	if run == "" {
		return nil, domain.ErrPostNotFound
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	p, err := m.ownPostLocked(ctx, postID)
	if err != nil {
		return nil, err
	}
	if p.Status == domain.PostStatusQueued && p.PublishRun == queued {
		p.Status, p.PublishRun, p.UpdatedAt = domain.PostStatusProcessing, run, time.Now().UTC()
	}
	if p.Status != domain.PostStatusProcessing || p.PublishRun != run {
		return nil, domain.ErrRunConflict
	}
	cp := m.enrichPost(p)
	return &cp, nil
}

func (m *InMemoryStore) RenewRun(ctx context.Context, postID, run string) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	p, err := m.ownPostLocked(ctx, postID)
	if err != nil || run == "" || p.Status != domain.PostStatusProcessing || p.PublishRun != run {
		return domain.ErrRunConflict
	}
	p.UpdatedAt = time.Now().UTC()
	return nil
}

func (m *InMemoryStore) MarkPostFailedOrRetry(ctx context.Context, postID, run string, end domain.RunFailure) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	if run == "" {
		return domain.ErrRunConflict
	}
	if end.NewRun == "" {
		end.NewRun = domain.NewRunID()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	p, err := m.ownPostLocked(ctx, postID)
	if err != nil {
		return err
	}
	if p.Status == domain.PostStatusFailed && p.PublishRun == end.NewRun {
		return nil
	}
	if (p.Status != domain.PostStatusQueued && p.Status != domain.PostStatusProcessing) || p.PublishRun != run {
		return domain.ErrRunConflict
	}
	p.Status, p.PublishRun, p.RetryCount, p.NextRetryAt = domain.PostStatusFailed, end.NewRun, end.RetryCount, storedTime(end.NextRetryAt)
	p.LastErrorCode, p.LastErrorMessage = end.Code, end.Message
	p.OutcomeUnknown = p.OutcomeUnknown || end.OutcomeUnknown
	p.UpdatedAt = time.Now().UTC()
	return nil
}

func (m *InMemoryStore) RecoverRuns(ctx context.Context, ages domain.RecoveryAges) ([]domain.RecoveredPost, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	orgID := TenantFromContext(ctx).OrganizationID
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now().UTC()
	var abandoned []*domain.Post
	for _, p := range m.posts {
		if p.OrganizationID == orgID && ((p.Status == domain.PostStatusProcessing && p.UpdatedAt.Before(now.Add(-ages.Running))) ||
			(p.Status == domain.PostStatusQueued && p.UpdatedAt.Before(now.Add(-ages.Queued)))) {
			abandoned = append(abandoned, p)
		}
	}
	sort.Slice(abandoned, func(i, j int) bool { return abandoned[i].UpdatedAt.Before(abandoned[j].UpdatedAt) })
	var recovered []domain.RecoveredPost
	taken := map[domain.RecoveryAction]int{}
	for _, p := range abandoned {
		action := domain.RecoveredQueued
		switch {
		case p.Status == domain.PostStatusProcessing:
			action = domain.RecoveredCut
		case dueAt(p).Before(now.Add(-ages.TooLate)):
			action = domain.RecoveredLate
		}
		if taken[action]++; taken[action] > recoveryBatch {
			continue
		}
		if action != domain.RecoveredQueued {
			p.LastErrorCode, p.LastErrorMessage, p.NextRetryAt = 0, domain.RecoveredLateMessage, nil
			if p.OutcomeUnknown {
				p.LastErrorMessage = domain.RecoveredLateUnknownMessage
			}
			if action == domain.RecoveredCut {
				p.RetryCount++
				p.OutcomeUnknown, p.LastErrorMessage = true, domain.RecoveredCutMessage
			}
			p.Status, p.PublishRun = domain.PostStatusFailed, domain.NewRunID()
		}
		p.UpdatedAt = now
		recovered = append(recovered, domain.RecoveredPost{Action: action, Post: domain.Post{ID: p.ID, OrganizationID: orgID, ChannelID: p.ChannelID, QueueTier: p.QueueTier,
			Status: p.Status, RetryCount: p.RetryCount, MaxRetries: p.MaxRetries, PublishRun: p.PublishRun, OutcomeUnknown: p.OutcomeUnknown}})
	}
	return recovered, nil
}

// dueAt is when a QUEUED post should have gone out: the latest of its schedule, its retry and its approval.
func dueAt(p *domain.Post) time.Time {
	due := p.ScheduledAt
	for _, t := range []*time.Time{p.NextRetryAt, p.ReviewedAt} {
		if t != nil && t.After(due) {
			due = *t
		}
	}
	return due
}
