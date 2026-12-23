package database

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// Page health storage (migration 000013): daily audience snapshots and per-post engagement.
// Every query is scoped by the tenant's organization_id; writes resolve the channel / post inside
// that organization, so an id from another workspace writes nothing.

// UpsertChannelDailyStat stores the audience snapshot for its UTC day, replacing an earlier one of that day.
func (s *PostgresStore) UpsertChannelDailyStat(ctx context.Context, st *domain.ChannelDailyStat) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	if !isUUID(st.ChannelID) {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO channel_daily_stats (organization_id, channel_id, stat_date, followers_count, fan_count, captured_at)
		SELECT c.organization_id, c.id, $3::date, $4, $5, $6 FROM channels c WHERE c.id = $2::uuid AND c.organization_id = $1
		ON CONFLICT (channel_id, stat_date) DO UPDATE SET followers_count = EXCLUDED.followers_count,
			fan_count = EXCLUDED.fan_count, captured_at = EXCLUDED.captured_at;`,
		TenantFromContext(ctx).OrganizationID, st.ChannelID, st.Date, st.Followers, st.Fans, st.CapturedAt.UTC())
	return err
}

// ListChannelDailyStats returns a Page's snapshots from the given UTC day on, oldest first.
func (s *PostgresStore) ListChannelDailyStats(ctx context.Context, channelID string, from time.Time) ([]domain.ChannelDailyStat, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	out := []domain.ChannelDailyStat{}
	if !isUUID(channelID) {
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT stat_date::text, followers_count, fan_count, captured_at::text FROM channel_daily_stats
		WHERE organization_id = $1 AND channel_id = $2::uuid AND stat_date >= $3::date ORDER BY stat_date ASC;`,
		TenantFromContext(ctx).OrganizationID, channelID, from.UTC().Format("2006-01-02"))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var d domain.ChannelDailyStat
		var captured string
		if err := rows.Scan(&d.Date, &d.Followers, &d.Fans, &captured); err != nil {
			return nil, err
		}
		d.OrganizationID, d.ChannelID, d.CapturedAt = TenantFromContext(ctx).OrganizationID, channelID, parsePGTime(captured)
		out = append(out, d)
	}
	return out, rows.Err()
}

// UpsertPostStat stores the latest engagement read of a post of the tenant.
func (s *PostgresStore) UpsertPostStat(ctx context.Context, st *domain.PostStat) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	if !isUUID(st.PostID) {
		return nil
	}
	var missing any
	if st.MissingSince != nil {
		missing = st.MissingSince.UTC()
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO post_stats (post_id, organization_id, channel_id, reactions, comments, shares, missing_checks, missing_since, checked_at)
		SELECT p.id, p.organization_id, p.channel_id, $3, $4, $5, $6, $7, $8 FROM posts p WHERE p.id = $2::uuid AND p.organization_id = $1
		ON CONFLICT (post_id) DO UPDATE SET reactions = EXCLUDED.reactions, comments = EXCLUDED.comments, shares = EXCLUDED.shares,
			missing_checks = EXCLUDED.missing_checks, missing_since = EXCLUDED.missing_since, checked_at = EXCLUDED.checked_at
		WHERE post_stats.organization_id = EXCLUDED.organization_id;`,
		TenantFromContext(ctx).OrganizationID, st.PostID, st.Reactions, st.Comments, st.Shares, st.MissingChecks, missing, st.CheckedAt.UTC())
	return err
}

// ListPostStats returns the stored engagement of the given posts of the tenant, keyed by post id.
func (s *PostgresStore) ListPostStats(ctx context.Context, postIDs []string) (map[string]domain.PostStat, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	out := map[string]domain.PostStat{}
	args := []any{TenantFromContext(ctx).OrganizationID}
	ph := make([]string, 0, len(postIDs))
	for _, id := range postIDs {
		if isUUID(id) {
			args = append(args, id)
			ph = append(ph, "$"+strconv.Itoa(len(args))+"::uuid")
		}
	}
	if len(ph) == 0 {
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT post_id::text, channel_id::text, reactions, comments, shares, missing_checks,
		COALESCE(missing_since::text, ''), checked_at::text FROM post_stats
		WHERE organization_id = $1 AND post_id IN (`+strings.Join(ph, ", ")+`);`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var st domain.PostStat
		var missing, checked string
		if err := rows.Scan(&st.PostID, &st.ChannelID, &st.Reactions, &st.Comments, &st.Shares, &st.MissingChecks, &missing, &checked); err != nil {
			return nil, err
		}
		st.OrganizationID, st.CheckedAt = TenantFromContext(ctx).OrganizationID, parsePGTime(checked)
		if missing != "" {
			t := parsePGTime(missing)
			st.MissingSince = &t
		}
		out[st.PostID] = st
	}
	return out, rows.Err()
}

// In-memory twins.

func (m *InMemoryStore) UpsertChannelDailyStat(ctx context.Context, st *domain.ChannelDailyStat) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	orgID := TenantFromContext(ctx).OrganizationID
	if c, ok := m.channels[st.ChannelID]; !ok || c.OrganizationID != orgID {
		return nil
	}
	if m.dailyStats == nil {
		m.dailyStats = map[string]domain.ChannelDailyStat{}
	}
	cp := *st
	cp.OrganizationID = orgID
	m.dailyStats[st.ChannelID+"|"+st.Date] = cp
	return nil
}

func (m *InMemoryStore) ListChannelDailyStats(ctx context.Context, channelID string, from time.Time) ([]domain.ChannelDailyStat, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	orgID := TenantFromContext(ctx).OrganizationID
	fromDay := from.UTC().Format("2006-01-02")
	out := []domain.ChannelDailyStat{}
	for _, d := range m.dailyStats {
		if d.OrganizationID == orgID && d.ChannelID == channelID && d.Date >= fromDay {
			out = append(out, d)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Date < out[b].Date })
	return out, nil
}

func (m *InMemoryStore) UpsertPostStat(ctx context.Context, st *domain.PostStat) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	orgID := TenantFromContext(ctx).OrganizationID
	p, ok := m.posts[st.PostID]
	if !ok || p.OrganizationID != orgID {
		return nil
	}
	if m.postStats == nil {
		m.postStats = map[string]domain.PostStat{}
	}
	cp := *st
	cp.OrganizationID, cp.ChannelID = orgID, p.ChannelID
	if st.MissingSince != nil {
		t := *st.MissingSince
		cp.MissingSince = &t
	}
	m.postStats[st.PostID] = cp
	return nil
}

func (m *InMemoryStore) ListPostStats(ctx context.Context, postIDs []string) (map[string]domain.PostStat, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	orgID := TenantFromContext(ctx).OrganizationID
	out := map[string]domain.PostStat{}
	for _, id := range postIDs {
		if st, ok := m.postStats[id]; ok && st.OrganizationID == orgID {
			out[id] = st
		}
	}
	return out, nil
}
