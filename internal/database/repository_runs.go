package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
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
	return n, commitChange(tx)
}

// commitChange commits the change of a post. The error is domain.ErrMaybeStored only if the commit has been sent:
// database/sql refuses it by itself when the context has ended.
func commitChange(tx *sql.Tx) error {
	err := tx.Commit()
	if err == nil || errors.Is(err, sql.ErrTxDone) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("%w: %w", domain.ErrMaybeStored, err)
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
	_, updateErr := s.updatePost(ctx, `UPDATE posts SET status = 'QUEUED', publish_run = $1, scheduled_at = $2, updated_at = NOW()
		WHERE id = $3::uuid AND organization_id = $4 AND status IN ('SCHEDULED', 'FAILED') AND publish_run = $5`,
		run, at, postID, TenantFromContext(ctx).OrganizationID, from)
	post, err := s.postInRun(ctx, postID, domain.PostStatusQueued, run) // it is, also when only the answer was lost
	if err != nil && updateErr != nil {
		return nil, updateErr
	}
	return post, err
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

// SavePublishHandle stores the sealed handle of the publication the run, or the poll that goes on with it, works on. How an
// earlier run ended says nothing about it any more: recovery would take a publication that has gone on for one that nobody
// confirms. The note on a waiting post, whom its platform waits for, stays.
func (s *PostgresStore) SavePublishHandle(ctx context.Context, postID, run, sealed string) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	if run == "" || sealed == "" || !isUUID(postID) {
		return domain.ErrRunConflict
	}
	n, err := s.updatePost(ctx, `UPDATE posts SET encrypted_publish_handle = $1, last_error_code = 0,
			last_error_message = CASE WHEN status = 'PROCESSING' THEN '' ELSE last_error_message END, updated_at = NOW()
		WHERE id = $2::uuid AND organization_id = $3 AND status IN ('PROCESSING', 'AWAITING_PLATFORM') AND publish_run = $4`,
		sealed, postID, TenantFromContext(ctx).OrganizationID, run)
	if err == nil && n == 0 {
		return domain.ErrRunConflict
	}
	return err
}

// DropPublishHandle gives up the open publication of a post before the run starts another one. The old one may still come
// out, so the post stays unconfirmed until it is PUBLISHED.
func (s *PostgresStore) DropPublishHandle(ctx context.Context, postID, run string) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	if run == "" || !isUUID(postID) {
		return domain.ErrRunConflict
	}
	n, err := s.updatePost(ctx, `UPDATE posts SET encrypted_publish_handle = '', outcome_unknown = TRUE, last_error_code = 0, last_error_message = '', updated_at = NOW()
		WHERE id = $1::uuid AND organization_id = $2 AND status = 'PROCESSING' AND publish_run = $3`, postID, TenantFromContext(ctx).OrganizationID, run)
	if err == nil && n == 0 {
		return domain.ErrRunConflict
	}
	return err
}

// MarkPostAwaiting ends a run whose platform is still working. The post keeps its run id, which now belongs to the polls;
// the first one is due after firstPoll. A post without a handle is refused: nobody could ask about it.
func (s *PostgresStore) MarkPostAwaiting(ctx context.Context, postID, run string, firstPoll time.Duration) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	if run == "" || !isUUID(postID) {
		return domain.ErrRunConflict
	}
	n, err := s.updatePost(ctx, `UPDATE posts SET status = 'AWAITING_PLATFORM', awaiting_since = NOW(),
			next_poll_at = NOW() + $1::double precision * INTERVAL '1 second', next_retry_at = NULL, last_error_code = 0, last_error_message = '', updated_at = NOW()
		WHERE id = $2::uuid AND organization_id = $3 AND status = 'PROCESSING' AND publish_run = $4 AND encrypted_publish_handle <> ''`,
		firstPoll.Seconds(), postID, TenantFromContext(ctx).OrganizationID, run)
	if err != nil || n == 1 {
		return err
	}
	_, err = s.postInRun(ctx, postID, domain.PostStatusAwaitingPlatform, run)
	return err
}

// ClaimPoll takes the waiting post of the workspace whose platform has to be asked first, if one is due. For the time of
// the lease no other process takes it; PlanPoll or the end of the wait replaces the lease. nil: none is due.
func (s *PostgresStore) ClaimPoll(ctx context.Context, lease time.Duration) (*domain.AwaitingPost, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := setLockTimeout(ctx, tx, postLockTimeout); err != nil {
		return nil, err
	}
	var id, run, waited string
	err = tx.QueryRowContext(ctx, `UPDATE posts SET next_poll_at = NOW() + $2::double precision * INTERVAL '1 second'
		WHERE organization_id = $1 AND id = (
			SELECT id FROM posts WHERE organization_id = $1 AND status = 'AWAITING_PLATFORM' AND next_poll_at <= NOW()
			ORDER BY next_poll_at LIMIT 1 FOR UPDATE SKIP LOCKED)
		RETURNING id::text, publish_run, EXTRACT(EPOCH FROM NOW() - awaiting_since)::double precision::text`,
		TenantFromContext(ctx).OrganizationID, lease.Seconds()).Scan(&id, &run, &waited)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	seconds, err := strconv.ParseFloat(waited, 64)
	if err != nil {
		return nil, fmt.Errorf("waited time %q: %w", waited, err)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	post, err := s.postInRun(ctx, id, domain.PostStatusAwaitingPlatform, run)
	if err != nil {
		return nil, err
	}
	return &domain.AwaitingPost{Post: post, Waited: time.Duration(seconds * float64(time.Second))}, nil
}

// PlanPoll makes the next question of a waiting post due after the given time.
func (s *PostgresStore) PlanPoll(ctx context.Context, postID, run string, after time.Duration) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	if run == "" || !isUUID(postID) {
		return domain.ErrRunConflict
	}
	n, err := s.updatePost(ctx, `UPDATE posts SET next_poll_at = NOW() + $1::double precision * INTERVAL '1 second'
		WHERE id = $2::uuid AND organization_id = $3 AND status = 'AWAITING_PLATFORM' AND publish_run = $4`,
		after.Seconds(), postID, TenantFromContext(ctx).OrganizationID, run)
	if err == nil && n == 0 {
		return domain.ErrRunConflict
	}
	return err
}

// MarkPostHandedOver notes on a waiting post that its platform waits for the owner of the account.
func (s *PostgresStore) MarkPostHandedOver(ctx context.Context, postID, run string) error {
	return s.changeAwaiting(ctx, "last_error_message = $4", postID, run, domain.HandedOverMessage)
}

// CancelAwaitingPost cancels a post that its platform keeps until the owner of the account posts it. Nobody asks about it
// any more. If it turns out to be posted all the same, PUBLISHED wins.
func (s *PostgresStore) CancelAwaitingPost(ctx context.Context, postID, run string) error {
	return s.changeAwaiting(ctx, "status = 'CANCELLED', encrypted_publish_handle = '', awaiting_since = NULL, next_poll_at = NULL, last_error_message = ''", postID, run)
}

func (s *PostgresStore) changeAwaiting(ctx context.Context, set, postID, run string, args ...any) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	if run == "" || !isUUID(postID) {
		return domain.ErrRunConflict
	}
	n, err := s.updatePost(ctx, `UPDATE posts SET `+set+`, updated_at = NOW()
		WHERE id = $1::uuid AND organization_id = $2 AND status = 'AWAITING_PLATFORM' AND publish_run = $3`,
		append([]any{postID, TenantFromContext(ctx).OrganizationID, run}, args...)...)
	if err == nil && n == 0 {
		return domain.ErrRunConflict
	}
	return err
}

// MarkPostFailedOrRetry ends the run of a QUEUED post (its job could not be pushed), of a PROCESSING one, or the wait of
// an AWAITING_PLATFORM one.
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
			last_error_code = $4, last_error_message = $5, outcome_unknown = outcome_unknown OR $6::boolean,
			encrypted_publish_handle = CASE WHEN $7::boolean THEN '' ELSE encrypted_publish_handle END, awaiting_since = NULL, next_poll_at = NULL, updated_at = NOW()
		WHERE id = $8::uuid AND organization_id = $9 AND status IN ('QUEUED', 'PROCESSING', 'AWAITING_PLATFORM') AND publish_run = $10`,
		end.NewRun, end.RetryCount, end.NextRetryAt, end.Code, end.Message, end.OutcomeUnknown, end.DropHandle, postID, TenantFromContext(ctx).OrganizationID, run)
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
	// Post.MayGiveUp: a person has the platform asked about the publication. That is never too late, and what follows from
	// the answer is for the person to decide.
	asked := func(notConfirmed string) string {
		return "(encrypted_publish_handle <> '' AND starts_with(last_error_message, " + notConfirmed + "))"
	}
	var recovered []domain.RecoveredPost
	for _, step := range []struct {
		action domain.RecoveryAction
		where  string
		set    string
		args   []any
	}{
		{domain.RecoveredCut, "status = 'PROCESSING' AND encrypted_publish_handle = '' AND " + older,
			`status = 'FAILED', publish_run = gen_random_uuid()::text, retry_count = p.retry_count + 1, next_retry_at = NULL,
			 last_error_code = 0, last_error_message = $3, outcome_unknown = TRUE`,
			[]any{ages.Running.Seconds(), domain.RecoveredCutMessage}},
		{domain.RecoveredCut, "status = 'PROCESSING' AND encrypted_publish_handle <> '' AND " + older,
			// The next run continues the publication. Without an attempt left a person decides, as they do after a question,
			// which has brought nothing and leaves the post as it was.
			`status = 'FAILED', publish_run = gen_random_uuid()::text, last_error_code = 0,
			 retry_count = CASE WHEN ` + asked("$7") + ` THEN p.retry_count ELSE p.retry_count + 1 END,
			 last_error_message = CASE WHEN ` + asked("$7") + ` THEN p.last_error_message ELSE $3 END,
			 next_retry_at = CASE WHEN p.retry_count + 1 < p.max_retries AND NOT p.outcome_unknown AND NOT ` + asked("$7") + `
				THEN NOW() + (CASE p.retry_count + 1 WHEN 1 THEN $4 WHEN 2 THEN $5 ELSE $6 END)::double precision * INTERVAL '1 second' END`,
			[]any{ages.Running.Seconds(), domain.RecoveredOpenMessage, domain.RetryDelay(1).Seconds(), domain.RetryDelay(2).Seconds(), domain.RetryDelay(3).Seconds(), domain.NotConfirmed}},
		{domain.RecoveredLate, "status = 'QUEUED' AND " + older + " AND " + dueAt + " < " + late + " AND NOT " + asked("$4"),
			`status = 'FAILED', publish_run = gen_random_uuid()::text, next_retry_at = NULL,
			 last_error_code = 0, last_error_message = CASE WHEN p.outcome_unknown OR p.encrypted_publish_handle <> '' THEN $6 ELSE $5 END`,
			[]any{ages.Queued.Seconds(), ages.TooLate.Seconds(), domain.NotConfirmed, domain.RecoveredLateMessage, domain.RecoveredLateUnknownMessage}},
		{domain.RecoveredQueued, "status = 'QUEUED' AND " + older + " AND (" + dueAt + " >= " + late + " OR " + asked("$4") + ")",
			`publish_run = p.publish_run`,
			[]any{ages.Queued.Seconds(), ages.TooLate.Seconds(), domain.NotConfirmed}},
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
		RETURNING p.id::text, p.channel_id::text, p.queue_tier, p.status, p.retry_count::text, p.max_retries::text, p.publish_run, p.outcome_unknown::text,
			p.encrypted_publish_handle, COALESCE(p.next_retry_at::text, '')`,
		append([]any{orgID}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var posts []domain.Post
	for rows.Next() {
		p := domain.Post{OrganizationID: orgID}
		var retries, maxRetries, unknown, retryAt string
		if err := rows.Scan(&p.ID, &p.ChannelID, &p.QueueTier, &p.Status, &retries, &maxRetries, &p.PublishRun, &unknown, &p.EncryptedPublishHandle, &retryAt); err != nil {
			return nil, err
		}
		p.RetryCount, _ = strconv.Atoi(retries)
		p.MaxRetries, _ = strconv.Atoi(maxRetries)
		p.OutcomeUnknown = pgBool(unknown)
		if retryAt != "" {
			t := parsePGTime(retryAt)
			p.NextRetryAt = &t
		}
		posts = append(posts, p)
	}
	return posts, rows.Err()
}

// committedOf returns the posts whose change is in the database although the commit failed with cause. A post that cannot
// be read counts too: an alert too many is better than a post that ends without one.
func (s *PostgresStore) committedOf(ctx context.Context, recovered []domain.RecoveredPost, cause error) ([]domain.RecoveredPost, error) {
	var kept []domain.RecoveredPost
	for _, r := range recovered {
		if _, err := s.postInRun(ctx, r.Post.ID, r.Post.Status, r.Post.PublishRun); !errors.Is(err, domain.ErrRunConflict) && !errors.Is(err, domain.ErrPostNotFound) {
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

// awaiting is what AWAITING_PLATFORM adds to a post.
type awaiting struct{ since, nextPoll time.Time }

// ownRunLocked returns the post if the caller's run, or its polls, still holds it; the caller holds m.mu.
func (m *InMemoryStore) ownRunLocked(ctx context.Context, postID, run string, statuses ...string) (*domain.Post, error) {
	p, err := m.ownPostLocked(ctx, postID)
	if err != nil || run == "" || p.PublishRun != run || !slices.Contains(statuses, p.Status) {
		return nil, domain.ErrRunConflict
	}
	return p, nil
}

func (m *InMemoryStore) SavePublishHandle(ctx context.Context, postID, run, sealed string) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	p, err := m.ownRunLocked(ctx, postID, run, domain.PostStatusProcessing, domain.PostStatusAwaitingPlatform)
	if err != nil || sealed == "" {
		return domain.ErrRunConflict
	}
	if p.Status == domain.PostStatusProcessing {
		p.LastErrorMessage = ""
	}
	p.EncryptedPublishHandle, p.LastErrorCode, p.UpdatedAt = sealed, 0, time.Now().UTC()
	return nil
}

func (m *InMemoryStore) DropPublishHandle(ctx context.Context, postID, run string) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	p, err := m.ownRunLocked(ctx, postID, run, domain.PostStatusProcessing)
	if err != nil {
		return domain.ErrRunConflict
	}
	p.EncryptedPublishHandle, p.OutcomeUnknown, p.LastErrorCode, p.LastErrorMessage, p.UpdatedAt = "", true, 0, "", time.Now().UTC()
	return nil
}

func (m *InMemoryStore) MarkPostAwaiting(ctx context.Context, postID, run string, firstPoll time.Duration) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, err := m.ownPostLocked(ctx, postID); err != nil {
		return err
	}
	p, err := m.ownRunLocked(ctx, postID, run, domain.PostStatusProcessing, domain.PostStatusAwaitingPlatform)
	if err != nil {
		return err
	}
	if p.Status == domain.PostStatusAwaitingPlatform {
		return nil
	}
	if p.EncryptedPublishHandle == "" {
		return domain.ErrRunConflict
	}
	now := time.Now().UTC()
	p.Status, p.NextRetryAt, p.LastErrorCode, p.LastErrorMessage, p.UpdatedAt = domain.PostStatusAwaitingPlatform, nil, 0, "", now
	m.awaiting[postID] = &awaiting{since: now, nextPoll: now.Add(firstPoll)}
	return nil
}

func (m *InMemoryStore) ClaimPoll(ctx context.Context, lease time.Duration) (*domain.AwaitingPost, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	orgID := TenantFromContext(ctx).OrganizationID
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now().UTC()
	var first *domain.Post
	for id, a := range m.awaiting {
		if p := m.posts[id]; p.OrganizationID == orgID && !a.nextPoll.After(now) && (first == nil || a.nextPoll.Before(m.awaiting[first.ID].nextPoll)) {
			first = p
		}
	}
	if first == nil {
		return nil, nil
	}
	a := m.awaiting[first.ID]
	a.nextPoll = now.Add(lease)
	cp := m.enrichPost(first)
	return &domain.AwaitingPost{Post: &cp, Waited: now.Sub(a.since)}, nil
}

func (m *InMemoryStore) PlanPoll(ctx context.Context, postID, run string, after time.Duration) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, err := m.ownRunLocked(ctx, postID, run, domain.PostStatusAwaitingPlatform); err != nil {
		return err
	}
	m.awaiting[postID].nextPoll = time.Now().UTC().Add(after)
	return nil
}

func (m *InMemoryStore) MarkPostHandedOver(ctx context.Context, postID, run string) error {
	return m.changeAwaiting(ctx, postID, run, func(p *domain.Post) { p.LastErrorMessage = domain.HandedOverMessage })
}

func (m *InMemoryStore) CancelAwaitingPost(ctx context.Context, postID, run string) error {
	return m.changeAwaiting(ctx, postID, run, func(p *domain.Post) {
		p.Status, p.EncryptedPublishHandle, p.LastErrorMessage = domain.PostStatusCancelled, "", ""
		delete(m.awaiting, postID)
	})
}

func (m *InMemoryStore) changeAwaiting(ctx context.Context, postID, run string, change func(*domain.Post)) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	p, err := m.ownRunLocked(ctx, postID, run, domain.PostStatusAwaitingPlatform)
	if err != nil {
		return err
	}
	change(p)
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
	if (p.Status != domain.PostStatusQueued && !inRun(p.Status)) || p.PublishRun != run {
		return domain.ErrRunConflict
	}
	p.Status, p.PublishRun, p.RetryCount, p.NextRetryAt = domain.PostStatusFailed, end.NewRun, end.RetryCount, storedTime(end.NextRetryAt)
	p.LastErrorCode, p.LastErrorMessage = end.Code, end.Message
	p.OutcomeUnknown = p.OutcomeUnknown || end.OutcomeUnknown
	if end.DropHandle {
		p.EncryptedPublishHandle = ""
	}
	delete(m.awaiting, postID)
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
		case dueAt(p).Before(now.Add(-ages.TooLate)) && !p.MayGiveUp():
			action = domain.RecoveredLate
		}
		if taken[action]++; taken[action] > recoveryBatch {
			continue
		}
		if action == domain.RecoveredCut && p.MayGiveUp() {
			p.Status, p.PublishRun, p.LastErrorCode, p.NextRetryAt = domain.PostStatusFailed, domain.NewRunID(), 0, nil
		} else if action != domain.RecoveredQueued {
			p.LastErrorCode, p.LastErrorMessage, p.NextRetryAt = 0, domain.RecoveredLateMessage, nil
			if p.MayBePublic() {
				p.LastErrorMessage = domain.RecoveredLateUnknownMessage
			}
			if action == domain.RecoveredCut {
				p.RetryCount++
				if !p.HasPublishHandle() {
					p.OutcomeUnknown, p.LastErrorMessage = true, domain.RecoveredCutMessage
				} else {
					p.LastErrorMessage = domain.RecoveredOpenMessage
					if p.RetryCount < p.MaxRetries && !p.OutcomeUnknown {
						next := now.Add(domain.RetryDelay(p.RetryCount))
						p.NextRetryAt = &next
					}
				}
			}
			p.Status, p.PublishRun = domain.PostStatusFailed, domain.NewRunID()
		}
		p.UpdatedAt = now
		recovered = append(recovered, domain.RecoveredPost{Action: action, Post: domain.Post{ID: p.ID, OrganizationID: orgID, ChannelID: p.ChannelID, QueueTier: p.QueueTier,
			Status: p.Status, RetryCount: p.RetryCount, MaxRetries: p.MaxRetries, PublishRun: p.PublishRun, OutcomeUnknown: p.OutcomeUnknown,
			EncryptedPublishHandle: p.EncryptedPublishHandle, NextRetryAt: p.NextRetryAt}})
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
