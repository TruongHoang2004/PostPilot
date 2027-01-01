package database

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// FindMediaAssets returns the files of the current organization that have one of these public URLs, spelled exactly like
// this. A URL of anything else is simply not in the answer.
func (s *PostgresStore) FindMediaAssets(ctx context.Context, urls []string) ([]domain.MediaAsset, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	if len(urls) == 0 {
		return nil, nil
	}
	args, wanted := []any{TenantFromContext(ctx).OrganizationID}, make([]string, len(urls))
	for i, url := range urls {
		args = append(args, url)
		wanted[i] = fmt.Sprintf("$%d", len(args))
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id::text, organization_id::text, file_name, storage_key, public_url, mime_type, file_size_bytes, duration_seconds, created_at::text
		FROM media_assets WHERE organization_id = $1 AND public_url IN (`+strings.Join(wanted, ", ")+`) ORDER BY id;`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var assets []domain.MediaAsset
	for rows.Next() {
		var a domain.MediaAsset
		var created string
		if err := rows.Scan(&a.ID, &a.OrganizationID, &a.FileName, &a.StorageKey, &a.PublicURL, &a.MimeType, &a.FileSizeBytes, &a.DurationSeconds, &created); err != nil {
			return nil, err
		}
		a.CreatedAt = parsePGTime(created)
		assets = append(assets, a)
	}
	return assets, rows.Err()
}

// FindMediaAssets is the in-memory twin of the PostgreSQL implementation.
func (m *InMemoryStore) FindMediaAssets(ctx context.Context, urls []string) ([]domain.MediaAsset, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var assets []domain.MediaAsset
	for _, a := range m.media {
		if a.OrganizationID == TenantFromContext(ctx).OrganizationID && slices.Contains(urls, a.PublicURL) {
			assets = append(assets, *a)
		}
	}
	slices.SortFunc(assets, func(a, b domain.MediaAsset) int { return strings.Compare(a.ID, b.ID) })
	return assets, nil
}
