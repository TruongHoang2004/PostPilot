package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// Media cleanup after publishing, and the "media not found" check that keeps new posts and library
// items away from files cleanup has removed.
//
// Locking: every write that references bucket media takes FOR SHARE on the matching media_assets rows
// inside its transaction, and CommitMediaCleanup takes FOR UPDATE on the rows it deletes before it
// checks who still uses them. So a post saved concurrently is either seen as a holder (the files stay)
// or refused with domain.MediaNotFoundError; it never ends up pointing at a deleted file.

// SetOwnedMediaBaseURL sets the public base URL of PostPilot's bucket. URLs under it must match a media
// asset when a post or library item is saved; empty (the default) disables that check.
func (s *PostgresStore) SetOwnedMediaBaseURL(base string) { s.ownedMediaBase = base }

// SetOwnedMediaBaseURL is the in-memory twin of the PostgreSQL implementation.
func (m *InMemoryStore) SetOwnedMediaBaseURL(base string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ownedMediaBase = base
}

type sqlQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// jsonList encodes a string list for `jsonb_array_elements_text($n::jsonb)` (the driver has no arrays).
func jsonList(v []string) string {
	if len(v) == 0 {
		return "[]"
	}
	raw, _ := json.Marshal(v)
	return string(raw)
}

// holdingStatusList is the SQL literal list of domain.MediaHoldingPostStatuses (constants, never input).
func holdingStatusList() string {
	quoted := make([]string, len(domain.MediaHoldingPostStatuses))
	for i, st := range domain.MediaHoldingPostStatuses {
		quoted[i] = "'" + st + "'"
	}
	return strings.Join(quoted, ",")
}

func missingMedia(owned []string, found map[string]bool) error {
	var missing []string
	seen := map[string]bool{}
	for _, u := range owned {
		if !found[u] && !seen[u] {
			seen[u] = true
			missing = append(missing, u)
		}
	}
	if len(missing) > 0 {
		return &domain.MediaNotFoundError{URLs: missing}
	}
	return nil
}

// lockOwnedMedia takes FOR SHARE on the media assets behind the bucket URLs in urls and fails with
// *domain.MediaNotFoundError when one has none. URLs outside the bucket are not checked.
func (s *PostgresStore) lockOwnedMedia(ctx context.Context, q sqlQuerier, urls []string) error {
	owned := domain.OwnedMediaURLs(s.ownedMediaBase, urls)
	if len(owned) == 0 {
		return nil
	}
	rows, err := q.QueryContext(ctx, `SELECT public_url FROM media_assets
		WHERE public_url IN (SELECT jsonb_array_elements_text($1::jsonb)) FOR SHARE`, jsonList(owned))
	if err != nil {
		return err
	}
	defer rows.Close()
	found := map[string]bool{}
	for rows.Next() {
		var u string
		if err := rows.Scan(&u); err != nil {
			return err
		}
		found[u] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return missingMedia(owned, found)
}

func assetIDsAndURLs(assets []domain.MediaAsset) (ids, urls []string) {
	for _, a := range assets {
		ids = append(ids, a.ID)
		if a.PublicURL != "" {
			urls = append(urls, a.PublicURL)
		}
	}
	return ids, urls
}

// mediaHeld reports whether any of the assets is still used by a post that may publish it, by a library
// item (active or archived), or by a comment that is not posted yet (post or library comment). It looks
// across all organizations: a URL copied into another workspace keeps the file too.
func mediaHeld(ctx context.Context, run sqlRunner, assets []domain.MediaAsset) (bool, error) {
	ids, urls := assetIDsAndURLs(assets)
	var held string
	err := run.QueryRowContext(ctx, `SELECT (
		EXISTS (SELECT 1 FROM posts p WHERE p.status IN (`+holdingStatusList()+`)
			AND p.media_urls ?| ARRAY(SELECT jsonb_array_elements_text($2::jsonb)))
		OR EXISTS (SELECT 1 FROM library_items li
			WHERE li.media_urls ?| ARRAY(SELECT jsonb_array_elements_text($2::jsonb)))
		OR EXISTS (SELECT 1 FROM comment_attachments a JOIN post_comments c ON c.id = a.comment_id
			WHERE a.media_asset_id::text IN (SELECT jsonb_array_elements_text($1::jsonb)) AND c.status <> 'POSTED')
	)::text;`, jsonList(ids), jsonList(urls)).Scan(&held)
	if err != nil {
		return false, err
	}
	return held == "true" || held == "t", nil
}

const mediaAssetColumns = `m.id::text, m.organization_id::text, m.file_name, m.storage_key, m.public_url, m.mime_type,
	m.file_size_bytes, m.duration_seconds, m.created_at::text`

func (s *PostgresStore) queryMediaAssets(ctx context.Context, query string, args ...any) ([]domain.MediaAsset, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.MediaAsset
	for rows.Next() {
		var a domain.MediaAsset
		var created string
		if err := rows.Scan(&a.ID, &a.OrganizationID, &a.FileName, &a.StorageKey, &a.PublicURL, &a.MimeType, &a.FileSizeBytes, &a.DurationSeconds, &created); err != nil {
			return nil, err
		}
		a.CreatedAt = parsePGTime(created)
		out = append(out, a)
	}
	return out, rows.Err()
}

// LoadMediaCleanupPlan returns the post with the media assets of its organization behind its media URLs
// and behind its comments' attachments.
func (s *PostgresStore) LoadMediaCleanupPlan(ctx context.Context, postID string) (*domain.MediaCleanupPlan, error) {
	post, err := s.GetPostByID(ctx, postID)
	if err != nil {
		return nil, err
	}
	orgID := TenantFromContext(ctx).OrganizationID
	plan := &domain.MediaCleanupPlan{Post: post}
	if plan.PostAssets, err = s.queryMediaAssets(ctx, `SELECT `+mediaAssetColumns+` FROM media_assets m
		WHERE m.organization_id = $1 AND m.public_url IN (SELECT jsonb_array_elements_text($2::jsonb))
		ORDER BY m.created_at;`, orgID, jsonList(post.MediaURLs)); err != nil {
		return nil, err
	}
	if plan.CommentAssets, err = s.queryMediaAssets(ctx, `SELECT DISTINCT `+mediaAssetColumns+` FROM media_assets m
		JOIN comment_attachments a ON a.media_asset_id = m.id
		JOIN post_comments c ON c.id = a.comment_id
		WHERE c.organization_id = $1 AND c.post_id = $2::uuid AND m.organization_id = $1;`, orgID, postID); err != nil {
		return nil, err
	}
	return plan, nil
}

// MediaStillHeld is a read-only pre-check (no lock): CommitMediaCleanup checks again under lock.
func (s *PostgresStore) MediaStillHeld(ctx context.Context, assets []domain.MediaAsset) (bool, error) {
	if len(assets) == 0 {
		return false, nil
	}
	return mediaHeld(ctx, s.db, assets)
}

// CommitMediaCleanup locks the assets, re-checks holders, calls deleteObjects (which removes the files
// from the bucket), deletes the asset rows and, when newMediaURLs is not nil, replaces the post's
// media_urls, all in one transaction. A holder found under lock returns domain.ErrMediaHeld and changes
// nothing; a deleteObjects failure rolls everything back so the cleanup can run again.
func (s *PostgresStore) CommitMediaCleanup(ctx context.Context, postID string, assets []domain.MediaAsset, newMediaURLs []string, deleteObjects func(context.Context) error) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	if len(assets) == 0 {
		return nil
	}
	orgID := TenantFromContext(ctx).OrganizationID
	ids, _ := assetIDsAndURLs(assets)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `SELECT id::text FROM media_assets
		WHERE organization_id = $1 AND id::text IN (SELECT jsonb_array_elements_text($2::jsonb)) FOR UPDATE`, orgID, jsonList(ids))
	if err != nil {
		return err
	}
	for rows.Next() {
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	held, err := mediaHeld(ctx, tx, assets)
	if err != nil {
		return err
	}
	if held {
		return domain.ErrMediaHeld
	}
	if err := deleteObjects(ctx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM media_assets
		WHERE organization_id = $1 AND id::text IN (SELECT jsonb_array_elements_text($2::jsonb))`, orgID, jsonList(ids)); err != nil {
		return err
	}
	if newMediaURLs != nil {
		if _, err := tx.ExecContext(ctx, `UPDATE posts SET media_urls = $1::jsonb, updated_at = NOW()
			WHERE id = $2::uuid AND organization_id = $3 AND status = 'PUBLISHED'`, jsonList(newMediaURLs), postID, orgID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ---------------------------------------------------------------------------
// InMemoryStore
// ---------------------------------------------------------------------------

// missingOwnedMediaLocked is the in-memory twin of lockOwnedMedia (the store mutex is the lock).
func (m *InMemoryStore) missingOwnedMediaLocked(urls []string) error {
	owned := domain.OwnedMediaURLs(m.ownedMediaBase, urls)
	if len(owned) == 0 {
		return nil
	}
	found := map[string]bool{}
	for _, a := range m.media {
		found[a.PublicURL] = true
	}
	return missingMedia(owned, found)
}

// LoadMediaCleanupPlan is the in-memory twin of the PostgreSQL implementation.
func (m *InMemoryStore) LoadMediaCleanupPlan(ctx context.Context, postID string) (*domain.MediaCleanupPlan, error) {
	post, err := m.GetPostByID(ctx, postID)
	if err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	plan := &domain.MediaCleanupPlan{Post: post}
	for _, a := range m.media {
		if a.OrganizationID == post.OrganizationID && slices.Contains(post.MediaURLs, a.PublicURL) {
			plan.PostAssets = append(plan.PostAssets, *a)
		}
	}
	slices.SortFunc(plan.PostAssets, func(x, y domain.MediaAsset) int { return x.CreatedAt.Compare(y.CreatedAt) })
	seen := map[string]bool{}
	if stored, ok := m.posts[postID]; ok {
		for _, c := range stored.Comments {
			for _, att := range c.Attachments {
				a, ok := m.media[att.MediaAssetID]
				if ok && a.OrganizationID == post.OrganizationID && !seen[a.ID] {
					seen[a.ID] = true
					plan.CommentAssets = append(plan.CommentAssets, *a)
				}
			}
		}
	}
	return plan, nil
}

func (m *InMemoryStore) mediaHeldLocked(assets []domain.MediaAsset) bool {
	ids, urls := assetIDsAndURLs(assets)
	usesURL := func(list []string) bool {
		for _, u := range list {
			if slices.Contains(urls, u) {
				return true
			}
		}
		return false
	}
	unpostedAttachment := func(comments []domain.PostComment) bool {
		for _, c := range comments {
			if c.Status == domain.CommentPosted {
				continue
			}
			for _, a := range c.Attachments {
				if slices.Contains(ids, a.MediaAssetID) {
					return true
				}
			}
		}
		return false
	}
	for _, p := range m.posts {
		if slices.Contains(domain.MediaHoldingPostStatuses, p.Status) && usesURL(p.MediaURLs) {
			return true
		}
		if unpostedAttachment(p.Comments) {
			return true
		}
	}
	for id, item := range m.library {
		if usesURL(item.MediaURLs) || unpostedAttachment(m.libraryComments[id]) {
			return true
		}
	}
	return false
}

// MediaStillHeld is the in-memory twin of the PostgreSQL implementation.
func (m *InMemoryStore) MediaStillHeld(ctx context.Context, assets []domain.MediaAsset) (bool, error) {
	if len(assets) == 0 {
		return false, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.mediaHeldLocked(assets), nil
}

// CommitMediaCleanup is the in-memory twin of the PostgreSQL implementation.
func (m *InMemoryStore) CommitMediaCleanup(ctx context.Context, postID string, assets []domain.MediaAsset, newMediaURLs []string, deleteObjects func(context.Context) error) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	if len(assets) == 0 {
		return nil
	}
	orgID := TenantFromContext(ctx).OrganizationID
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.mediaHeldLocked(assets) {
		return domain.ErrMediaHeld
	}
	if deleteObjects == nil {
		return errors.New("deleteObjects is required")
	}
	if err := deleteObjects(ctx); err != nil {
		return err
	}
	for _, a := range assets {
		if stored, ok := m.media[a.ID]; ok && stored.OrganizationID == orgID {
			delete(m.media, a.ID)
		}
	}
	if p, ok := m.posts[postID]; ok && newMediaURLs != nil && p.OrganizationID == orgID && p.Status == domain.PostStatusPublished {
		p.MediaURLs = append([]string{}, newMediaURLs...)
		p.UpdatedAt = time.Now().UTC()
	}
	return nil
}

// ListMediaCleanupTargets lists, across organizations, the PUBLISHED posts that still have a media asset
// of their organization behind a media URL or a comment attachment, oldest publication first.
func (s *PostgresStore) ListMediaCleanupTargets(ctx context.Context) ([]domain.MediaCleanupTarget, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT p.id::text, p.organization_id::text, o.name
		FROM posts p JOIN organizations o ON o.id = p.organization_id
		WHERE p.status = 'PUBLISHED' AND (
			EXISTS (SELECT 1 FROM media_assets m WHERE m.organization_id = p.organization_id
				AND m.public_url IN (SELECT jsonb_array_elements_text(p.media_urls)))
			OR EXISTS (SELECT 1 FROM post_comments c
				JOIN comment_attachments a ON a.comment_id = c.id
				JOIN media_assets m ON m.id = a.media_asset_id AND m.organization_id = c.organization_id
				WHERE c.post_id = p.id))
		ORDER BY p.published_at NULLS LAST, p.id;`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.MediaCleanupTarget
	for rows.Next() {
		var t domain.MediaCleanupTarget
		if err := rows.Scan(&t.PostID, &t.OrganizationID, &t.OrganizationName); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ListMediaCleanupTargets is the in-memory twin of the PostgreSQL implementation.
func (m *InMemoryStore) ListMediaCleanupTargets(ctx context.Context) ([]domain.MediaCleanupTarget, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	type ordered struct {
		t  domain.MediaCleanupTarget
		at time.Time
	}
	var found []ordered
	for _, p := range m.posts {
		if p.Status != domain.PostStatusPublished || !m.hasCleanupMediaLocked(p) {
			continue
		}
		name := ""
		if o, ok := m.organizations[p.OrganizationID]; ok {
			name = o.Name
		}
		at := time.Time{}
		if p.PublishedAt != nil {
			at = *p.PublishedAt
		}
		found = append(found, ordered{domain.MediaCleanupTarget{PostID: p.ID, OrganizationID: p.OrganizationID, OrganizationName: name}, at})
	}
	slices.SortFunc(found, func(a, b ordered) int {
		if c := a.at.Compare(b.at); c != 0 {
			return c
		}
		return strings.Compare(a.t.PostID, b.t.PostID)
	})
	out := make([]domain.MediaCleanupTarget, len(found))
	for i, f := range found {
		out[i] = f.t
	}
	return out, nil
}

func (m *InMemoryStore) hasCleanupMediaLocked(p *domain.Post) bool {
	for _, a := range m.media {
		if a.OrganizationID == p.OrganizationID && slices.Contains(p.MediaURLs, a.PublicURL) {
			return true
		}
	}
	for _, c := range p.Comments {
		for _, att := range c.Attachments {
			if a, ok := m.media[att.MediaAssetID]; ok && a.OrganizationID == p.OrganizationID {
				return true
			}
		}
	}
	return false
}
