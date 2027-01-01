package database

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// WithTenantContext attaches a TenantContext to the given context.
func WithTenantContext(ctx context.Context, tc *domain.TenantContext) context.Context {
	return domain.WithTenantContext(ctx, tc)
}

// TenantFromContext returns only an explicitly scoped tenant; absence grants no identity or permissions.
func TenantFromContext(ctx context.Context) *domain.TenantContext {
	return domain.TenantFromContext(ctx)
}

// Store defines the storage Output Port interface for the entire system.
type Store interface {
	RegisterAccount(ctx context.Context, user *domain.User, orgName string) (*domain.User, *domain.Organization, error)
	// RegisterAccountWithIdentity provisions user + workspace and links an external identity atomically.
	RegisterAccountWithIdentity(ctx context.Context, user *domain.User, orgName, provider, providerUserID string) (*domain.User, *domain.Organization, error)
	GetUserByIdentity(ctx context.Context, provider, providerUserID string) (*domain.User, error)
	// LinkIdentity attaches an external identity to an existing user. Idempotent for the same user;
	// ErrIdentityTaken when the identity belongs to another user or the user already has one for the provider.
	LinkIdentity(ctx context.Context, userID, provider, providerUserID string) error
	UserHasIdentity(ctx context.Context, userID, provider string) (bool, error)
	UnlinkIdentity(ctx context.Context, userID, provider string) error
	CreateOAuthState(ctx context.Context, hash string, expires time.Time) error
	ConsumeOAuthState(ctx context.Context, hash string) error
	// OAuth connector authorization server (oauth_store.go). Tenant-free: ids are explicit.
	CreateOAuthCode(ctx context.Context, c *domain.OAuthCode) error
	ConsumeOAuthCode(ctx context.Context, hash string) (*domain.OAuthCode, error)
	CreateOAuthToken(ctx context.Context, t *domain.OAuthToken) error
	GetOAuthAccessToken(ctx context.Context, hash string) (*domain.OAuthToken, error)
	ConsumeOAuthRefreshToken(ctx context.Context, hash string) (*domain.OAuthToken, error)
	DeleteOAuthTokensForUser(ctx context.Context, userID string) (int, error)
	// Upload tickets (upload_ticket_store.go). Tenant-free: ids are explicit. Consume spends the ticket
	// atomically and otherwise returns ErrUploadTicketInvalid, ErrUploadTicketExpired or ErrUploadTicketUsed.
	CreateUploadTicket(ctx context.Context, t *domain.UploadTicket) error
	ConsumeUploadTicket(ctx context.Context, hash string) (*domain.UploadTicket, error)
	Ping(ctx context.Context) error
	ListOrganizationsForWorker(ctx context.Context) ([]domain.Organization, error)
	ClaimLegacyWorkspace(ctx context.Context, userID string) error
	// Channel Management
	UpsertChannel(ctx context.Context, channel *domain.Channel) (*domain.Channel, error)
	ListChannels(ctx context.Context) ([]domain.Channel, error)
	// FindChannelOrganization returns the workspace a Page is connected to ("" when it is free); it spans all workspaces.
	FindChannelOrganization(ctx context.Context, platform domain.PlatformType, externalID string) (string, error)
	// UpsertConnection records the platform account a workspace connected Pages with; ListConnections adds per-account Page health.
	UpsertConnection(ctx context.Context, c *domain.ChannelConnection) (*domain.ChannelConnection, error)
	ListConnections(ctx context.Context) ([]domain.ChannelConnection, error)
	GetChannelByID(ctx context.Context, id string) (*domain.Channel, error)
	DeleteChannel(ctx context.Context, id string) error
	UpdateChannelTokenStatus(ctx context.Context, id string, status string, checkedAt time.Time) error
	UpdateChannelRateLimit(ctx context.Context, id string, usage domain.RateLimitUsage) error
	// RefreshChannelCredential, MarkChannelTokenChecked, RenameChannel and RemoveChannel: see repository_credentials.go.
	RefreshChannelCredential(ctx context.Context, channelID string, lockTimeout time.Duration, fn CredentialFunc) (domain.ChannelCredential, error)
	MarkChannelTokenChecked(ctx context.Context, id string, checkedAt time.Time) error
	RenameChannel(ctx context.Context, id, name string) error
	RemoveChannel(ctx context.Context, id string, abandon bool, lockTimeout time.Duration) (removed domain.ChannelCredential, openPosts int, err error)

	// Post & Publishing Management (Core Domain)
	CreatePost(ctx context.Context, post *domain.Post) (*domain.Post, error)
	GetPostByID(ctx context.Context, id string) (*domain.Post, error)
	ListPosts(ctx context.Context, statusFilter string, limit int) ([]domain.Post, error)
	QueryPosts(ctx context.Context, q domain.PostQuery) ([]domain.Post, error)
	CreatePostsBatch(ctx context.Context, batch *domain.PostBatch, posts []*domain.Post) ([]*domain.Post, error)
	UpdatePost(ctx context.Context, postID string, patch domain.PostPatch) (*domain.Post, error)
	GetPostBatch(ctx context.Context, id string) (*domain.PostBatch, error)
	ClaimDuePosts(ctx context.Context, now time.Time, batchSize int) ([]domain.Post, error)
	// Runs: see domain/run.go and repository_runs.go.
	QueuePost(ctx context.Context, postID, from string, at time.Time) (*domain.Post, error)
	StartPost(ctx context.Context, postID, queued, run string) (*domain.Post, error)
	RenewRun(ctx context.Context, postID, run string) error
	SavePublishHandle(ctx context.Context, postID, run, sealed string) error
	DropPublishHandle(ctx context.Context, postID, run string) error
	MarkPostAwaiting(ctx context.Context, postID, run string, firstPoll time.Duration) error
	ClaimPoll(ctx context.Context, lease time.Duration) (*domain.AwaitingPost, error)
	PlanPoll(ctx context.Context, postID, run string, after time.Duration) error
	MarkPostHandedOver(ctx context.Context, postID, run string) error
	MarkPostPublished(ctx context.Context, postID string, pub domain.Publication) (domain.PublishRecord, error)
	MarkPostFailedOrRetry(ctx context.Context, postID, run string, end domain.RunFailure) error
	RecoverRuns(ctx context.Context, ages domain.RecoveryAges) ([]domain.RecoveredPost, error)
	CancelPost(ctx context.Context, postID string) error
	CancelAwaitingPost(ctx context.Context, postID, run string) error
	// UnschedulePost cancels like CancelPost but refuses a post that may be public.
	UnschedulePost(ctx context.Context, postID string) error
	// ListPostComments returns a post's comments in posting order; SetPostCommentResult records one outcome.
	ListPostComments(ctx context.Context, postID string) ([]domain.PostComment, error)
	ListLibraryItemComments(ctx context.Context, itemID string) ([]domain.PostComment, error)
	GetMediaAsset(ctx context.Context, id string) (*domain.MediaAsset, error)
	SetPostCommentResult(ctx context.Context, commentID, status, externalID, errMsg string) error
	// ClaimFailedComment moves one FAILED comment back to PENDING for a manual retry. It reports false when
	// the comment is not FAILED any more (posted, or already claimed by a concurrent retry).
	ClaimFailedComment(ctx context.Context, commentID string) (bool, error)

	// Page health (repository_health.go): daily audience snapshots and per-post engagement.
	UpsertChannelDailyStat(ctx context.Context, st *domain.ChannelDailyStat) error
	ListChannelDailyStats(ctx context.Context, channelID string, from time.Time) ([]domain.ChannelDailyStat, error)
	UpsertPostStat(ctx context.Context, st *domain.PostStat) error
	ListPostStats(ctx context.Context, postIDs []string) (map[string]domain.PostStat, error)

	// Content library (reusable ready-made posts; soft delete via archived_at)
	CreateLibraryItem(ctx context.Context, item *domain.LibraryItem) (*domain.LibraryItem, error)
	GetLibraryItem(ctx context.Context, id string) (*domain.LibraryItem, error)
	QueryLibraryItems(ctx context.Context, q domain.LibraryQuery) ([]domain.LibraryItem, error)
	UpdateLibraryItem(ctx context.Context, id string, patch domain.LibraryPatch) (*domain.LibraryItem, error)
	DeleteLibraryItem(ctx context.Context, id string) error
	RestoreLibraryItem(ctx context.Context, id string) (*domain.LibraryItem, error)

	// Users
	CreateUser(ctx context.Context, u *domain.User) (*domain.User, error)
	GetUserByEmail(ctx context.Context, email string) (*domain.User, error)
	GetUserByID(ctx context.Context, id string) (*domain.User, error)

	// Organizations & Members
	CreateOrganization(ctx context.Context, org *domain.Organization, ownerUserID string) (*domain.Organization, error)
	GetOrganizationByID(ctx context.Context, id string) (*domain.Organization, error)
	ListUserOrganizations(ctx context.Context, userID string) ([]domain.Organization, error)
	ListOrganizationMembers(ctx context.Context, orgID string) ([]domain.OrganizationMember, error)
	AddOrganizationMember(ctx context.Context, m *domain.OrganizationMember) (*domain.OrganizationMember, error)
	UpdateOrganizationMemberRole(ctx context.Context, orgID string, memberID string, newRole domain.OrgRole) error
	RemoveOrganizationMember(ctx context.Context, orgID string, memberID string) error
	CreateInvitation(ctx context.Context, inv *domain.OrganizationInvitation) (*domain.OrganizationInvitation, error)
	GetInvitationByToken(ctx context.Context, token string) (*domain.OrganizationInvitation, error)
	AcceptInvitation(ctx context.Context, token string, userID string) (*domain.OrganizationMember, error)

	// Channel Groups & Permissions
	CreateChannelGroup(ctx context.Context, g *domain.ChannelGroup) (*domain.ChannelGroup, error)
	ListChannelGroups(ctx context.Context, orgID string) ([]domain.ChannelGroup, error)
	GetChannelGroupByID(ctx context.Context, orgID string, groupID string) (*domain.ChannelGroup, error)
	DeleteChannelGroup(ctx context.Context, orgID string, groupID string) error
	SetChannelGroupChannels(ctx context.Context, orgID string, groupID string, channelIDs []string) error
	SetChannelGroupPermission(ctx context.Context, p *domain.ChannelGroupPermission) (*domain.ChannelGroupPermission, error)
	DeleteChannelGroupPermission(ctx context.Context, orgID string, groupID string, memberID string) error
	ListChannelGroupPermissions(ctx context.Context, orgID string, groupID string) ([]domain.ChannelGroupPermission, error)
	GetUserChannelRoles(ctx context.Context, orgID string, userID string, channelID string) ([]domain.GroupRole, error)

	// Post Workflow & Approvals
	ReviewPost(ctx context.Context, postID string, reviewerID string, action domain.ApprovalAction, feedbackNote string) (*domain.Post, error)
	ListPostApprovals(ctx context.Context, postID string) ([]domain.PostApproval, error)

	// Audit Logs & Media Assets
	InsertAuditLog(ctx context.Context, log *domain.AuditLog) error
	ListAuditLogs(ctx context.Context, orgID string, limit int) ([]domain.AuditLog, error)
	InsertPublishLog(ctx context.Context, logEntry *domain.PublishLog) error
	ListPublishLogsByPost(ctx context.Context, postID string) ([]domain.PublishLog, error)
	CreateMediaAsset(ctx context.Context, asset *domain.MediaAsset) (*domain.MediaAsset, error)
	FindMediaAssets(ctx context.Context, urls []string) ([]domain.MediaAsset, error)

	// Media cleanup after publishing (repository_media_cleanup.go).
	LoadMediaCleanupPlan(ctx context.Context, postID string) (*domain.MediaCleanupPlan, error)
	MediaStillHeld(ctx context.Context, assets []domain.MediaAsset) (bool, error)
	CommitMediaCleanup(ctx context.Context, postID string, assets []domain.MediaAsset, newMediaURLs []string, deleteObjects func(context.Context) error) error
	// ListMediaCleanupTargets lists published posts of every organization that still have media assets
	// (operator backfill; no tenant required).
	ListMediaCleanupTargets(ctx context.Context) ([]domain.MediaCleanupTarget, error)
	GetSystemStats(ctx context.Context) (*domain.SystemStats, error)
}

// PostgresStore implements Store backed by PostgreSQL.
type PostgresStore struct {
	db *sql.DB
	// ownedMediaBase is the public base URL of PostPilot's bucket; empty disables the "media not found" check.
	ownedMediaBase string
}

// NewPostgresStore initializes a PostgreSQL repository.
func NewPostgresStore(db *sql.DB) *PostgresStore {
	return &PostgresStore{db: db}
}

func (s *PostgresStore) UpsertChannel(ctx context.Context, c *domain.Channel) (*domain.Channel, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	if c.OrganizationID != "" && c.OrganizationID != TenantFromContext(ctx).OrganizationID {
		err := errors.New("organization mismatch")
		return nil, err
	}

	c.Platform = domain.NormalizePlatform(c.Platform)
	if c.OrganizationID == "" {
		c.OrganizationID = TenantFromContext(ctx).OrganizationID
	}
	c.TokenExpiresAt, c.RefreshTokenExpiresAt = storedTime(c.TokenExpiresAt), storedTime(c.RefreshTokenExpiresAt)

	query := `
	INSERT INTO channels (
		organization_id, platform, external_id, name, category, encrypted_access_token, token_status, is_active,
		connection_id, token_expires_at, encrypted_refresh_token, refresh_token_expires_at, updated_at
	) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, NOW())
	ON CONFLICT (organization_id, platform, external_id) DO UPDATE SET
		name = EXCLUDED.name,
		category = EXCLUDED.category,
		encrypted_access_token = EXCLUDED.encrypted_access_token,
		token_status = EXCLUDED.token_status,
		is_active = EXCLUDED.is_active,
		connection_id = COALESCE(EXCLUDED.connection_id, channels.connection_id),
		token_expires_at = EXCLUDED.token_expires_at,
		encrypted_refresh_token = EXCLUDED.encrypted_refresh_token,
		refresh_token_expires_at = EXCLUDED.refresh_token_expires_at,
		updated_at = NOW()
	RETURNING id, organization_id::text, created_at::text, updated_at::text;`

	var orgIDStr, createdAtStr, updatedAtStr string
	err := s.db.QueryRowContext(
		ctx, query,
		c.OrganizationID, string(c.Platform), c.ExternalID, c.Name, c.Category, c.EncryptedAccessToken, c.TokenStatus, c.IsActive,
		nullableUUID(c.ConnectionID), c.TokenExpiresAt, c.EncryptedRefreshToken, c.RefreshTokenExpiresAt,
	).Scan(&c.ID, &orgIDStr, &createdAtStr, &updatedAtStr)
	if err != nil {
		return nil, err
	}
	c.OrganizationID = orgIDStr
	c.CreatedAt = parsePGTime(createdAtStr)
	c.UpdatedAt = parsePGTime(updatedAtStr)
	return c, nil
}

// nullableUUID maps "" to NULL so an unset connection never overwrites an existing one.
func nullableUUID(id string) any {
	if id == "" {
		return nil
	}
	return id
}

func (s *PostgresStore) UpsertConnection(ctx context.Context, c *domain.ChannelConnection) (*domain.ChannelConnection, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	orgID := TenantFromContext(ctx).OrganizationID
	if c.OrganizationID != "" && c.OrganizationID != orgID {
		return nil, errors.New("organization mismatch")
	}
	c.OrganizationID = orgID
	c.Platform = domain.NormalizePlatform(c.Platform)
	var createdStr, updatedStr string
	err := s.db.QueryRowContext(ctx, `
	INSERT INTO channel_connections (organization_id, platform, account_id, account_name, connected_by_user_id, updated_at)
	VALUES ($1, $2, $3, $4, $5, NOW())
	ON CONFLICT (organization_id, platform, account_id) DO UPDATE SET
		account_name = EXCLUDED.account_name,
		connected_by_user_id = EXCLUDED.connected_by_user_id,
		updated_at = NOW()
	RETURNING id, created_at::text, updated_at::text`,
		orgID, string(c.Platform), c.AccountID, c.AccountName, c.ConnectedByUserID).Scan(&c.ID, &createdStr, &updatedStr)
	if err != nil {
		return nil, err
	}
	c.CreatedAt, c.UpdatedAt = parsePGTime(createdStr), parsePGTime(updatedStr)
	return c, nil
}

func (s *PostgresStore) ListConnections(ctx context.Context) ([]domain.ChannelConnection, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `
	SELECT cc.id, cc.organization_id::text, cc.platform, cc.account_id, cc.account_name, cc.connected_by_user_id,
	       COALESCE(u.full_name, ''), cc.created_at::text, cc.updated_at::text,
	       COUNT(c.id)::text,
	       COUNT(c.id) FILTER (WHERE c.token_status = 'ACTIVE' AND c.is_active)::text,
	       COUNT(c.id) FILTER (WHERE c.token_status = 'EXPIRED')::text,
	       COALESCE(array_to_string(array_agg(c.name ORDER BY c.name) FILTER (WHERE c.id IS NOT NULL), E'\n'), '')
	FROM channel_connections cc
	LEFT JOIN channels c ON c.connection_id = cc.id
	LEFT JOIN users u ON u.id::text = cc.connected_by_user_id
	WHERE cc.organization_id = $1
	GROUP BY cc.id, u.full_name
	ORDER BY cc.created_at DESC`, TenantFromContext(ctx).OrganizationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.ChannelConnection
	for rows.Next() {
		var c domain.ChannelConnection
		var platform, created, updated, total, active, expired, names string
		if err := rows.Scan(&c.ID, &c.OrganizationID, &platform, &c.AccountID, &c.AccountName, &c.ConnectedByUserID, &c.ConnectedByName, &created, &updated, &total, &active, &expired, &names); err != nil {
			return nil, err
		}
		c.Platform = domain.NormalizePlatform(domain.PlatformType(platform))
		c.CreatedAt, c.UpdatedAt = parsePGTime(created), parsePGTime(updated)
		c.PageCount, _ = strconv.Atoi(total)
		c.ActivePageCount, _ = strconv.Atoi(active)
		c.ExpiredPageCount, _ = strconv.Atoi(expired)
		c.PageNames = []string{}
		if names != "" {
			c.PageNames = strings.Split(names, "\n")
		}
		c.Status = domain.ConnectionStatus(c.PageCount, c.ExpiredPageCount)
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *PostgresStore) FindChannelOrganization(ctx context.Context, platform domain.PlatformType, externalID string) (string, error) {
	var org string
	err := s.db.QueryRowContext(ctx, `SELECT organization_id::text FROM channels WHERE platform = $1 AND external_id = $2 LIMIT 1`, string(domain.NormalizePlatform(platform)), externalID).Scan(&org)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return org, err
}

func (s *PostgresStore) ListChannels(ctx context.Context) ([]domain.Channel, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}

	orgID := TenantFromContext(ctx).OrganizationID

	query := `
	SELECT c.id, c.organization_id::text, c.platform, c.external_id, c.name, c.category, c.encrypted_access_token, c.token_status,
	       COALESCE(c.last_checked_at::text, ''),
	       c.rate_limit_call_count::text, c.rate_limit_total_time::text, c.rate_limit_total_cputime::text,
	       c.is_active::text, c.created_at::text, c.updated_at::text,
	       COALESCE(c.connection_id::text, ''), COALESCE(cc.account_id, ''), COALESCE(cc.account_name, ''), COALESCE(cc.connected_by_user_id, ''),
	       c.encrypted_refresh_token, ` + utcText("c.token_expires_at") + `, ` + utcText("c.refresh_token_expires_at") + `
	FROM channels c
	LEFT JOIN channel_connections cc ON cc.id = c.connection_id
	WHERE c.organization_id = $1
	ORDER BY c.created_at DESC;`

	rows, err := s.db.QueryContext(ctx, query, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var channels []domain.Channel
	for rows.Next() {
		var c domain.Channel
		var orgIDStr, platformStr, lastCheckedStr, callStr, timeStr, cpuStr, activeStr, createdStr, updatedStr, expiresStr, refreshExpiresStr string
		if err := rows.Scan(
			&c.ID, &orgIDStr, &platformStr, &c.ExternalID, &c.Name, &c.Category, &c.EncryptedAccessToken, &c.TokenStatus,
			&lastCheckedStr, &callStr, &timeStr, &cpuStr, &activeStr, &createdStr, &updatedStr,
			&c.ConnectionID, &c.ConnectedAccountID, &c.ConnectedAccountName, &c.ConnectedByUserID,
			&c.EncryptedRefreshToken, &expiresStr, &refreshExpiresStr,
		); err != nil {
			return nil, err
		}
		if err := scanUTC(expiresStr, &c.TokenExpiresAt, refreshExpiresStr, &c.RefreshTokenExpiresAt); err != nil {
			return nil, err
		}
		c.OrganizationID = orgIDStr
		c.Platform = domain.NormalizePlatform(domain.PlatformType(platformStr))
		if lastCheckedStr != "" {
			t := parsePGTime(lastCheckedStr)
			c.LastCheckedAt = &t
		}
		c.RateLimitCallCount, _ = strconv.Atoi(callStr)
		c.RateLimitTotalTime, _ = strconv.Atoi(timeStr)
		c.RateLimitTotalCPU, _ = strconv.Atoi(cpuStr)
		c.IsActive = activeStr == "true" || activeStr == "t"
		c.CreatedAt = parsePGTime(createdStr)
		c.UpdatedAt = parsePGTime(updatedAtOrCreated(updatedStr, createdStr))
		channels = append(channels, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return channels, nil
}

func (s *PostgresStore) GetChannelByID(ctx context.Context, id string) (*domain.Channel, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}

	query := `
	SELECT id, organization_id::text, platform, external_id, name, category, encrypted_access_token, token_status,
	       COALESCE(last_checked_at::text, ''),
	       rate_limit_call_count::text, rate_limit_total_time::text, rate_limit_total_cputime::text,
	       is_active::text, created_at::text, updated_at::text,
	       encrypted_refresh_token, ` + utcText("token_expires_at") + `, ` + utcText("refresh_token_expires_at") + `
	FROM channels
	WHERE id = $1 AND organization_id = $2;`

	var c domain.Channel
	var orgIDStr, platformStr, lastCheckedStr, callStr, timeStr, cpuStr, activeStr, createdStr, updatedStr, expiresStr, refreshExpiresStr string
	err := s.db.QueryRowContext(ctx, query, id, TenantFromContext(ctx).OrganizationID).Scan(
		&c.ID, &orgIDStr, &platformStr, &c.ExternalID, &c.Name, &c.Category, &c.EncryptedAccessToken, &c.TokenStatus,
		&lastCheckedStr,
		&callStr, &timeStr, &cpuStr, &activeStr, &createdStr, &updatedStr,
		&c.EncryptedRefreshToken, &expiresStr, &refreshExpiresStr,
	)
	if err != nil {
		return nil, err
	}
	if err := scanUTC(expiresStr, &c.TokenExpiresAt, refreshExpiresStr, &c.RefreshTokenExpiresAt); err != nil {
		return nil, err
	}
	c.OrganizationID = orgIDStr
	tc := TenantFromContext(ctx)
	if tc != nil && tc.OrganizationID != "" && c.OrganizationID != tc.OrganizationID {
		return nil, errors.New("channel not found")
	}

	c.Platform = domain.NormalizePlatform(domain.PlatformType(platformStr))
	if lastCheckedStr != "" {
		t := parsePGTime(lastCheckedStr)
		c.LastCheckedAt = &t
	}
	c.RateLimitCallCount, _ = strconv.Atoi(callStr)
	c.RateLimitTotalTime, _ = strconv.Atoi(timeStr)
	c.RateLimitTotalCPU, _ = strconv.Atoi(cpuStr)
	c.IsActive = activeStr == "true" || activeStr == "t"
	c.CreatedAt = parsePGTime(createdStr)
	c.UpdatedAt = parsePGTime(updatedStr)
	return &c, nil
}

func (s *PostgresStore) DeleteChannel(ctx context.Context, id string) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, "DELETE FROM channels WHERE id=$1 AND organization_id=$2", id, TenantFromContext(ctx).OrganizationID)
	return affected(res, err)
}

func (s *PostgresStore) UpdateChannelTokenStatus(ctx context.Context, id string, status string, checkedAt time.Time) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}

	_, err := s.db.ExecContext(
		ctx,
		"UPDATE channels SET token_status = $1, last_checked_at = $2, updated_at = NOW() WHERE id = $3 AND organization_id = $4",
		status, checkedAt, id, TenantFromContext(ctx).OrganizationID,
	)
	return err
}

func (s *PostgresStore) UpdateChannelRateLimit(ctx context.Context, id string, usage domain.RateLimitUsage) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}

	_, err := s.db.ExecContext(
		ctx,
		`UPDATE channels
		 SET rate_limit_call_count = $1, rate_limit_total_time = $2, rate_limit_total_cputime = $3, updated_at = NOW()
		 WHERE id = $4 AND organization_id = $5`,
		usage.CallCount, usage.TotalTime, usage.TotalCPUTime, id, TenantFromContext(ctx).OrganizationID,
	)
	return err
}

func (s *PostgresStore) CreatePost(ctx context.Context, post *domain.Post) (*domain.Post, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	tc := TenantFromContext(ctx)
	if post.OrganizationID != "" && post.OrganizationID != tc.OrganizationID {
		return nil, errors.New("organization mismatch")
	}
	channel, err := s.GetChannelByID(ctx, post.ChannelID)
	if err != nil {
		return nil, err
	}
	if post.OrganizationID == "" {
		post.OrganizationID = tc.OrganizationID
	}
	if post.CreatedBy == "" {
		post.CreatedBy = tc.UserID
	}
	// One transaction: recovery would publish a post whose creation failed half way.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.lockOwnedMedia(ctx, tx, post.MediaURLs); err != nil {
		return nil, err
	}
	if err := insertPost(ctx, tx, post); err != nil {
		return nil, err
	}
	if err := s.commitCreated(ctx, tx, post); err != nil {
		return nil, err
	}
	enrichPostChannel(post, channel)
	return post, nil
}

func (s *PostgresStore) GetPostByID(ctx context.Context, id string) (*domain.Post, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	if !isUUID(id) {
		return nil, domain.ErrPostNotFound
	}
	query := "SELECT " + postSelectColumns + postSelectFrom + " WHERE p.id = $1::uuid AND p.organization_id = $2;"
	post, err := scanPost(s.db.QueryRowContext(ctx, query, id, TenantFromContext(ctx).OrganizationID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, domain.ErrPostNotFound
		}
		return nil, err
	}
	if tc := TenantFromContext(ctx); tc.OrganizationID != "" && post.OrganizationID != tc.OrganizationID {
		return nil, domain.ErrPostNotFound
	}
	return post, nil
}

// ListPosts keeps the historical status/limit listing (newest scheduled first) on top of QueryPosts.
func (s *PostgresStore) ListPosts(ctx context.Context, statusFilter string, limit int) ([]domain.Post, error) {
	return s.QueryPosts(ctx, listPostsQuery(statusFilter, limit))
}

// listPostsQuery preserves the legacy cap: limits outside 1..200 fall back to 50.
func listPostsQuery(statusFilter string, limit int) domain.PostQuery {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	q := domain.PostQuery{Limit: limit}
	if statusFilter != "" {
		q.Statuses = []string{statusFilter}
	}
	return q
}

// ClaimDuePosts implements Tenant-Fair Scheduling using ROW_NUMBER() per organization combined with FOR UPDATE SKIP
// LOCKED. The posts stand in line since they are due: one that is tried again since its new time. Otherwise posts that
// wait for their platform would come before all others at every scan. Those that waited for the same moment keep the
// order of their schedule.
func (s *PostgresStore) ClaimDuePosts(ctx context.Context, now time.Time, batchSize int) ([]domain.Post, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}

	// The condition stands twice: PostgreSQL repeats only the one on the locked row when somebody has changed the post
	// since the statement began.
	query := `
	WITH due_candidates AS (
		SELECT id, organization_id,
		       ROW_NUMBER() OVER (PARTITION BY organization_id ORDER BY CASE status WHEN 'FAILED' THEN next_retry_at ELSE scheduled_at END, scheduled_at) as rnum
		FROM posts
		WHERE organization_id = $3 AND ((status = 'SCHEDULED' AND scheduled_at <= $1)
		   OR (status = 'FAILED' AND retry_count < max_retries AND next_retry_at IS NOT NULL AND next_retry_at <= $1))
	),
	selected AS (
		SELECT p.id, dc.rnum
		FROM posts p
		JOIN due_candidates dc ON dc.id = p.id
		WHERE p.organization_id = $3 AND ((p.status = 'SCHEDULED' AND p.scheduled_at <= $1)
		   OR (p.status = 'FAILED' AND p.retry_count < p.max_retries AND p.next_retry_at IS NOT NULL AND p.next_retry_at <= $1))
		ORDER BY dc.rnum
		LIMIT $2
		FOR UPDATE OF p SKIP LOCKED
	),
	claimed AS (
		UPDATE posts p
		SET status = 'QUEUED', publish_run = gen_random_uuid()::text, updated_at = NOW()
		FROM selected
		WHERE p.id = selected.id AND p.organization_id=$3
		RETURNING p.id, p.organization_id::text AS organization, p.channel_id, p.queue_tier, p.retry_count::text AS retries, p.publish_run, selected.rnum
	)
	SELECT id, organization, channel_id, queue_tier, retries, publish_run FROM claimed ORDER BY rnum;` // an UPDATE returns the posts in any order

	rows, err := s.db.QueryContext(ctx, query, now, batchSize, TenantFromContext(ctx).OrganizationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var claimed []domain.Post
	for rows.Next() {
		var p domain.Post
		var orgIDStr, retryStr string
		if err := rows.Scan(&p.ID, &orgIDStr, &p.ChannelID, &p.QueueTier, &retryStr, &p.PublishRun); err != nil {
			return nil, err
		}
		p.OrganizationID = orgIDStr
		p.RetryCount, _ = strconv.Atoi(retryStr)
		p.Status = domain.PostStatusQueued
		claimed = append(claimed, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return claimed, nil
}

func (s *PostgresStore) CancelPost(ctx context.Context, postID string) error {
	return s.cancelPost(ctx, postID, "")
}

func (s *PostgresStore) UnschedulePost(ctx context.Context, postID string) error {
	return s.cancelPost(ctx, postID, " AND NOT outcome_unknown AND encrypted_publish_handle = ''")
}

func (s *PostgresStore) cancelPost(ctx context.Context, postID, only string) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	n, err := s.updatePost(ctx, "UPDATE posts SET status='CANCELLED',encrypted_publish_handle='',updated_at=NOW() WHERE id=$1 AND organization_id=$2 AND status IN ('DRAFT','SCHEDULED','QUEUED','FAILED','PENDING_APPROVAL','REJECTED')"+only, postID, TenantFromContext(ctx).OrganizationID)
	if err == nil && n != 1 {
		return errors.New("entity unavailable or state conflict")
	}
	return err
}

func (s *PostgresStore) CreateUser(ctx context.Context, u *domain.User) (*domain.User, error) {
	query := `
	INSERT INTO users (id, email, password_hash, full_name, avatar_url, is_active, created_at, updated_at)
	VALUES (COALESCE(NULLIF($1, '')::uuid, gen_random_uuid()), $2, $3, $4, $5, $6, NOW(), NOW())
	RETURNING id, created_at::text, updated_at::text;`

	var createdStr, updatedStr string
	err := s.db.QueryRowContext(
		ctx, query,
		u.ID, u.Email, u.PasswordHash, u.FullName, u.AvatarURL, u.IsActive,
	).Scan(&u.ID, &createdStr, &updatedStr)
	if err != nil {
		return nil, err
	}
	u.CreatedAt = parsePGTime(createdStr)
	u.UpdatedAt = parsePGTime(updatedStr)
	return u, nil
}

func (s *PostgresStore) GetUserByEmail(ctx context.Context, email string) (*domain.User, error) {
	query := `
	SELECT id, email, password_hash, full_name, avatar_url, is_active::text, created_at::text, updated_at::text
	FROM users
	WHERE LOWER(email) = LOWER($1);`

	var u domain.User
	var activeStr, createdStr, updatedStr string
	err := s.db.QueryRowContext(ctx, query, email).Scan(
		&u.ID, &u.Email, &u.PasswordHash, &u.FullName, &u.AvatarURL, &activeStr, &createdStr, &updatedStr,
	)
	if err != nil {
		return nil, err
	}
	u.IsActive = activeStr == "true" || activeStr == "t"
	u.CreatedAt = parsePGTime(createdStr)
	u.UpdatedAt = parsePGTime(updatedStr)
	return &u, nil
}

func (s *PostgresStore) GetUserByID(ctx context.Context, id string) (*domain.User, error) {
	query := `
	SELECT id, email, password_hash, full_name, avatar_url, is_active::text, created_at::text, updated_at::text
	FROM users
	WHERE id = $1;`

	var u domain.User
	var activeStr, createdStr, updatedStr string
	err := s.db.QueryRowContext(ctx, query, id).Scan(
		&u.ID, &u.Email, &u.PasswordHash, &u.FullName, &u.AvatarURL, &activeStr, &createdStr, &updatedStr,
	)
	if err != nil {
		return nil, err
	}
	u.IsActive = activeStr == "true" || activeStr == "t"
	u.CreatedAt = parsePGTime(createdStr)
	u.UpdatedAt = parsePGTime(updatedStr)
	return &u, nil
}

// ----------------------------------------------------------------------------
// Organizations & Members Implementation (Postgres)
// ----------------------------------------------------------------------------

func (s *PostgresStore) CreateOrganization(ctx context.Context, org *domain.Organization, ownerUserID string) (*domain.Organization, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	query := `
	INSERT INTO organizations (id, name, slug, created_at, updated_at)
	VALUES (COALESCE(NULLIF($1, '')::uuid, gen_random_uuid()), $2, $3, NOW(), NOW())
	RETURNING id, created_at::text, updated_at::text;`

	var createdStr, updatedStr string
	if err := tx.QueryRowContext(ctx, query, org.ID, org.Name, org.Slug).Scan(&org.ID, &createdStr, &updatedStr); err != nil {
		return nil, err
	}
	org.CreatedAt = parsePGTime(createdStr)
	org.UpdatedAt = parsePGTime(updatedStr)

	if ownerUserID != "" {
		memberQuery := `
		INSERT INTO organization_members (organization_id, user_id, org_role, created_at, updated_at)
		VALUES ($1, $2, 'OWNER', NOW(), NOW())
		ON CONFLICT (organization_id, user_id) DO NOTHING;`
		if _, err := tx.ExecContext(ctx, memberQuery, org.ID, ownerUserID); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return org, nil
}

func (s *PostgresStore) GetOrganizationByID(ctx context.Context, id string) (*domain.Organization, error) {
	query := `
	SELECT id, name, slug, created_at::text, updated_at::text
	FROM organizations
	WHERE id = $1;`

	var org domain.Organization
	var createdStr, updatedStr string
	if err := s.db.QueryRowContext(ctx, query, id).Scan(&org.ID, &org.Name, &org.Slug, &createdStr, &updatedStr); err != nil {
		return nil, err
	}
	org.CreatedAt = parsePGTime(createdStr)
	org.UpdatedAt = parsePGTime(updatedStr)
	return &org, nil
}

func (s *PostgresStore) ListUserOrganizations(ctx context.Context, userID string) ([]domain.Organization, error) {
	query := `
	SELECT o.id, o.name, o.slug, o.created_at::text, o.updated_at::text
	FROM organizations o
	JOIN organization_members om ON om.organization_id = o.id
	WHERE om.user_id = $1
	ORDER BY o.name ASC;`

	rows, err := s.db.QueryContext(ctx, query, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var list []domain.Organization
	for rows.Next() {
		var o domain.Organization
		var createdStr, updatedStr string
		if err := rows.Scan(&o.ID, &o.Name, &o.Slug, &createdStr, &updatedStr); err != nil {
			return nil, err
		}
		o.CreatedAt = parsePGTime(createdStr)
		o.UpdatedAt = parsePGTime(updatedStr)
		list = append(list, o)
	}
	return list, nil
}

func (s *PostgresStore) ListOrganizationMembers(ctx context.Context, orgID string) ([]domain.OrganizationMember, error) {
	query := `
	SELECT om.id, om.organization_id::text, om.user_id::text, om.org_role,
	       COALESCE(u.email, ''), COALESCE(u.full_name, ''),
	       om.created_at::text, om.updated_at::text
	FROM organization_members om
	LEFT JOIN users u ON u.id = om.user_id
	WHERE om.organization_id = $1
	ORDER BY om.created_at ASC;`

	rows, err := s.db.QueryContext(ctx, query, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var members []domain.OrganizationMember
	for rows.Next() {
		var m domain.OrganizationMember
		var roleStr, createdStr, updatedStr string
		if err := rows.Scan(
			&m.ID, &m.OrganizationID, &m.UserID, &roleStr,
			&m.UserEmail, &m.UserFullName,
			&createdStr, &updatedStr,
		); err != nil {
			return nil, err
		}
		m.OrgRole = domain.OrgRole(roleStr)
		m.CreatedAt = parsePGTime(createdStr)
		m.UpdatedAt = parsePGTime(updatedStr)
		members = append(members, m)
	}
	return members, nil
}

func (s *PostgresStore) AddOrganizationMember(ctx context.Context, m *domain.OrganizationMember) (*domain.OrganizationMember, error) {
	query := `
	INSERT INTO organization_members (organization_id, user_id, org_role, created_at, updated_at)
	VALUES ($1, $2, $3, NOW(), NOW())
	ON CONFLICT (organization_id, user_id) DO UPDATE SET
		org_role = EXCLUDED.org_role,
		updated_at = NOW()
	RETURNING id, created_at::text, updated_at::text;`

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if m.OrgRole != domain.OrgRoleOwner {
		if err := keepAnOwner(ctx, tx, m.OrganizationID, m.UserID); err != nil {
			return nil, err
		}
	}
	var createdStr, updatedStr string
	if err := tx.QueryRowContext(ctx, query, m.OrganizationID, m.UserID, string(m.OrgRole)).Scan(&m.ID, &createdStr, &updatedStr); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	m.CreatedAt = parsePGTime(createdStr)
	m.UpdatedAt = parsePGTime(updatedStr)

	// Fetch user details if not set
	if m.UserEmail == "" {
		_ = s.db.QueryRowContext(ctx, "SELECT email, full_name FROM users WHERE id = $1", m.UserID).Scan(&m.UserEmail, &m.UserFullName)
	}
	return m, nil
}

func (s *PostgresStore) UpdateOrganizationMemberRole(ctx context.Context, orgID string, memberID string, newRole domain.OrgRole) error {
	res, err := s.db.ExecContext(
		ctx,
		`UPDATE organization_members
		 SET org_role = $1, updated_at = NOW()
		 WHERE organization_id = $2 AND (id::text = $3 OR user_id::text = $3)`,
		string(newRole), orgID, memberID,
	)
	if err != nil {
		return err
	}
	rows, err := res.RowsAffected()
	if err == nil && rows == 0 {
		return errors.New("organization member not found")
	}
	return nil
}

// keepAnOwner fails when the member (membership or user id) is the organization's only owner.
// It locks the organization row for the rest of the transaction.
func keepAnOwner(ctx context.Context, tx *sql.Tx, orgID, memberID string) error {
	var locked string
	if err := tx.QueryRowContext(ctx, "SELECT id::text FROM organizations WHERE id = $1 FOR UPDATE", orgID).Scan(&locked); err != nil {
		return err
	}
	var targetOwners, otherOwners string
	err := tx.QueryRowContext(ctx, `
	SELECT COUNT(*) FILTER (WHERE id::text = $2 OR user_id::text = $2)::text,
	       COUNT(*) FILTER (WHERE id::text <> $2 AND user_id::text <> $2)::text
	FROM organization_members WHERE organization_id = $1 AND org_role = 'OWNER'`, orgID, memberID).Scan(&targetOwners, &otherOwners)
	if err != nil {
		return err
	}
	if targetOwners != "0" && otherOwners == "0" {
		return domain.ErrLastOwner
	}
	return nil
}

func (s *PostgresStore) RemoveOrganizationMember(ctx context.Context, orgID string, memberID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := keepAnOwner(ctx, tx, orgID, memberID); err != nil {
		return err
	}
	res, err := tx.ExecContext(
		ctx,
		`DELETE FROM organization_members
		 WHERE organization_id = $1 AND (id::text = $2 OR user_id::text = $2)`,
		orgID, memberID,
	)
	if err != nil {
		return err
	}
	rows, err := res.RowsAffected()
	if err == nil && rows == 0 {
		return errors.New("organization member not found")
	}
	return tx.Commit()
}

func (s *PostgresStore) CreateInvitation(ctx context.Context, inv *domain.OrganizationInvitation) (*domain.OrganizationInvitation, error) {
	if inv.OrganizationID == "" {
		inv.OrganizationID = TenantFromContext(ctx).OrganizationID
	}
	if inv.ExpiresAt.IsZero() {
		inv.ExpiresAt = time.Now().UTC().Add(7 * 24 * time.Hour)
	}

	query := `
	INSERT INTO organization_invitations (organization_id, email, org_role, invited_by, token_hash, expires_at, created_at)
	VALUES ($1, $2, $3, $4, $5, $6, NOW())
	RETURNING id, created_at::text;`

	var createdStr string
	err := s.db.QueryRowContext(
		ctx, query,
		inv.OrganizationID, inv.Email, string(inv.OrgRole), inv.InvitedBy, inv.TokenHash, inv.ExpiresAt,
	).Scan(&inv.ID, &createdStr)
	if err != nil {
		return nil, err
	}
	inv.CreatedAt = parsePGTime(createdStr)
	return inv, nil
}

func (s *PostgresStore) GetInvitationByToken(ctx context.Context, token string) (*domain.OrganizationInvitation, error) {
	query := `
	SELECT id, organization_id::text, email, org_role, invited_by::text, token_hash,
	       expires_at::text, COALESCE(accepted_at::text, ''), created_at::text
	FROM organization_invitations
	WHERE token_hash = $1;`

	var inv domain.OrganizationInvitation
	var roleStr, expStr, accStr, createdStr string
	err := s.db.QueryRowContext(ctx, query, token).Scan(
		&inv.ID, &inv.OrganizationID, &inv.Email, &roleStr, &inv.InvitedBy, &inv.TokenHash,
		&expStr, &accStr, &createdStr,
	)
	if err != nil {
		return nil, err
	}
	inv.OrgRole = domain.OrgRole(roleStr)
	inv.ExpiresAt = parsePGTime(expStr)
	if accStr != "" {
		t := parsePGTime(accStr)
		inv.AcceptedAt = &t
	}
	inv.CreatedAt = parsePGTime(createdStr)
	return &inv, nil
}

func (s *PostgresStore) AcceptInvitation(ctx context.Context, token string, userID string) (*domain.OrganizationMember, error) {
	inv, err := s.GetInvitationByToken(ctx, token)
	if err != nil {
		return nil, fmt.Errorf("invitation not found: %w", err)
	}
	if inv.AcceptedAt != nil {
		return nil, errors.New("invitation has already been accepted")
	}
	if inv.ExpiresAt.Before(time.Now().UTC()) {
		return nil, errors.New("invitation has expired")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	if inv.OrgRole != domain.OrgRoleOwner {
		if err := keepAnOwner(ctx, tx, inv.OrganizationID, userID); err != nil {
			return nil, err
		}
	}

	if _, err := tx.ExecContext(ctx, "UPDATE organization_invitations SET accepted_at = NOW() WHERE id = $1", inv.ID); err != nil {
		return nil, err
	}

	memberQuery := `
	INSERT INTO organization_members (organization_id, user_id, org_role, created_at, updated_at)
	VALUES ($1, $2, $3, NOW(), NOW())
	ON CONFLICT (organization_id, user_id) DO UPDATE SET
		org_role = EXCLUDED.org_role,
		updated_at = NOW()
	RETURNING id, created_at::text, updated_at::text;`

	var mem domain.OrganizationMember
	mem.OrganizationID = inv.OrganizationID
	mem.UserID = userID
	mem.OrgRole = inv.OrgRole
	var createdStr, updatedStr string
	if err := tx.QueryRowContext(ctx, memberQuery, mem.OrganizationID, mem.UserID, string(mem.OrgRole)).Scan(&mem.ID, &createdStr, &updatedStr); err != nil {
		return nil, err
	}
	mem.CreatedAt = parsePGTime(createdStr)
	mem.UpdatedAt = parsePGTime(updatedStr)

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &mem, nil
}

// ----------------------------------------------------------------------------
// Channel Groups & Permissions Implementation (Postgres)
// ----------------------------------------------------------------------------

func (s *PostgresStore) CreateChannelGroup(ctx context.Context, g *domain.ChannelGroup) (*domain.ChannelGroup, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	if g.OrganizationID != "" && g.OrganizationID != TenantFromContext(ctx).OrganizationID {
		err := errors.New("organization mismatch")
		return nil, err
	}

	if g.OrganizationID == "" {
		g.OrganizationID = TenantFromContext(ctx).OrganizationID
	}

	query := `
	INSERT INTO channel_groups (organization_id, name, description, require_approval, created_at, updated_at)
	VALUES ($1, $2, $3, $4, NOW(), NOW())
	RETURNING id, created_at::text, updated_at::text;`

	var createdStr, updatedStr string
	err := s.db.QueryRowContext(
		ctx, query,
		g.OrganizationID, g.Name, g.Description, g.RequireApproval,
	).Scan(&g.ID, &createdStr, &updatedStr)
	if err != nil {
		return nil, err
	}
	g.CreatedAt = parsePGTime(createdStr)
	g.UpdatedAt = parsePGTime(updatedStr)
	return g, nil
}

func (s *PostgresStore) ListChannelGroups(ctx context.Context, orgID string) ([]domain.ChannelGroup, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	if orgID != TenantFromContext(ctx).OrganizationID {
		err := errors.New("organization mismatch")
		return nil, err
	}

	query := `
	SELECT cg.id, cg.organization_id::text, cg.name, cg.description, cg.require_approval::text,
	       (SELECT COUNT(*) FROM channel_group_items cgi WHERE cgi.channel_group_id = cg.id)::text AS channel_count,
	       (SELECT COUNT(*) FROM channel_group_permissions cgp WHERE cgp.channel_group_id = cg.id)::text AS member_count,
	       cg.created_at::text, cg.updated_at::text
	FROM channel_groups cg
	WHERE cg.organization_id = $1
	ORDER BY cg.created_at DESC;`

	rows, err := s.db.QueryContext(ctx, query, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var groups []domain.ChannelGroup
	for rows.Next() {
		var g domain.ChannelGroup
		var reqAppStr, chCountStr, memCountStr, createdStr, updatedStr string
		if err := rows.Scan(
			&g.ID, &g.OrganizationID, &g.Name, &g.Description, &reqAppStr,
			&chCountStr, &memCountStr,
			&createdStr, &updatedStr,
		); err != nil {
			return nil, err
		}
		g.RequireApproval = reqAppStr == "true" || reqAppStr == "t"
		g.ChannelCount, _ = strconv.Atoi(chCountStr)
		g.MemberCount, _ = strconv.Atoi(memCountStr)
		g.CreatedAt = parsePGTime(createdStr)
		g.UpdatedAt = parsePGTime(updatedStr)
		groups = append(groups, g)
	}
	return groups, nil
}

func (s *PostgresStore) GetChannelGroupByID(ctx context.Context, orgID string, groupID string) (*domain.ChannelGroup, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	if orgID != TenantFromContext(ctx).OrganizationID {
		err := errors.New("organization mismatch")
		return nil, err
	}

	query := `
	SELECT cg.id, cg.organization_id::text, cg.name, cg.description, cg.require_approval::text,
	       (SELECT COUNT(*) FROM channel_group_items cgi WHERE cgi.channel_group_id = cg.id)::text AS channel_count,
	       (SELECT COUNT(*) FROM channel_group_permissions cgp WHERE cgp.channel_group_id = cg.id)::text AS member_count,
	       cg.created_at::text, cg.updated_at::text
	FROM channel_groups cg
	WHERE cg.id = $1 AND cg.organization_id = $2;`

	var g domain.ChannelGroup
	var reqAppStr, chCountStr, memCountStr, createdStr, updatedStr string
	err := s.db.QueryRowContext(ctx, query, groupID, orgID).Scan(
		&g.ID, &g.OrganizationID, &g.Name, &g.Description, &reqAppStr,
		&chCountStr, &memCountStr,
		&createdStr, &updatedStr,
	)
	if err != nil {
		return nil, err
	}
	g.RequireApproval = reqAppStr == "true" || reqAppStr == "t"
	g.ChannelCount, _ = strconv.Atoi(chCountStr)
	g.MemberCount, _ = strconv.Atoi(memCountStr)
	g.CreatedAt = parsePGTime(createdStr)
	g.UpdatedAt = parsePGTime(updatedStr)

	// Fetch associated channels
	chQuery := `
	SELECT c.id, c.organization_id::text, c.platform, c.external_id, c.name, c.category, c.token_status, c.is_active::text
	FROM channels c
	JOIN channel_group_items cgi ON cgi.channel_id = c.id
	WHERE cgi.channel_group_id = $1 AND c.organization_id = $2;`

	chRows, err := s.db.QueryContext(ctx, chQuery, groupID, orgID)
	if err != nil {
		return nil, err // never return a group with silently missing channels: approval rules depend on them
	}
	defer chRows.Close()
	for chRows.Next() {
		var ch domain.Channel
		var platStr, actStr string
		if err := chRows.Scan(&ch.ID, &ch.OrganizationID, &platStr, &ch.ExternalID, &ch.Name, &ch.Category, &ch.TokenStatus, &actStr); err != nil {
			return nil, err
		}
		ch.Platform = domain.NormalizePlatform(domain.PlatformType(platStr))
		ch.IsActive = actStr == "true" || actStr == "t"
		g.Channels = append(g.Channels, ch)
	}
	if err := chRows.Err(); err != nil {
		return nil, err
	}
	return &g, nil
}

func (s *PostgresStore) DeleteChannelGroup(ctx context.Context, orgID string, groupID string) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	if orgID != TenantFromContext(ctx).OrganizationID {
		err := errors.New("organization mismatch")
		return err
	}

	res, err := s.db.ExecContext(ctx, "DELETE FROM channel_groups WHERE id = $1 AND organization_id = $2", groupID, orgID)
	if err != nil {
		return err
	}
	rows, err := res.RowsAffected()
	if err == nil && rows == 0 {
		return errors.New("channel group not found")
	}
	return nil
}

func (s *PostgresStore) SetChannelGroupChannels(ctx context.Context, orgID string, groupID string, channelIDs []string) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	if orgID != TenantFromContext(ctx).OrganizationID {
		err := errors.New("organization mismatch")
		return err
	}

	for _, id := range channelIDs {
		if _, err := s.GetChannelByID(ctx, id); err != nil {
			return err
		}
	}

	var count int
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM channel_groups WHERE id = $1 AND organization_id = $2", groupID, orgID).Scan(&count)
	if err != nil || count == 0 {
		return errors.New("channel group not found")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, "DELETE FROM channel_group_items WHERE channel_group_id = $1", groupID); err != nil {
		return err
	}

	for _, chID := range channelIDs {
		if strings.TrimSpace(chID) == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO channel_group_items (channel_group_id, channel_id, created_at) VALUES ($1, $2, NOW()) ON CONFLICT DO NOTHING", groupID, chID); err != nil {
			return err
		}
	}

	return tx.Commit()
}

func (s *PostgresStore) SetChannelGroupPermission(ctx context.Context, p *domain.ChannelGroupPermission) (*domain.ChannelGroupPermission, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}

	if _, err := s.GetChannelGroupByID(ctx, TenantFromContext(ctx).OrganizationID, p.ChannelGroupID); err != nil {
		return nil, err
	}
	members, err := s.ListOrganizationMembers(ctx, TenantFromContext(ctx).OrganizationID)
	if err != nil {
		return nil, err
	}
	found := false
	for _, member := range members {
		if member.UserID == p.UserID {
			found = true
		}
	}
	if !found {
		return nil, errors.New("user does not belong to organization")
	}

	query := `
	INSERT INTO channel_group_permissions (channel_group_id, user_id, group_role, created_at, updated_at)
	VALUES ($1, $2, $3, NOW(), NOW())
	ON CONFLICT (channel_group_id, user_id) DO UPDATE SET
		group_role = EXCLUDED.group_role,
		updated_at = NOW()
	RETURNING id, created_at::text, updated_at::text;`

	var createdStr, updatedStr string
	err = s.db.QueryRowContext(
		ctx, query,
		p.ChannelGroupID, p.UserID, string(p.GroupRole),
	).Scan(&p.ID, &createdStr, &updatedStr)
	if err != nil {
		return nil, err
	}
	p.CreatedAt = parsePGTime(createdStr)
	p.UpdatedAt = parsePGTime(updatedStr)

	if p.UserEmail == "" {
		_ = s.db.QueryRowContext(ctx, "SELECT email, full_name FROM users WHERE id = $1", p.UserID).Scan(&p.UserEmail, &p.UserFullName)
	}
	return p, nil
}

func (s *PostgresStore) DeleteChannelGroupPermission(ctx context.Context, orgID string, groupID string, memberID string) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	if orgID != TenantFromContext(ctx).OrganizationID {
		err := errors.New("organization mismatch")
		return err
	}

	query := `
	DELETE FROM channel_group_permissions cgp
	USING channel_groups cg
	WHERE cgp.channel_group_id = cg.id
	  AND cg.organization_id = $1
	  AND cg.id = $2
	  AND (cgp.id::text = $3 OR cgp.user_id::text = $3);`

	res, err := s.db.ExecContext(ctx, query, orgID, groupID, memberID)
	if err != nil {
		return err
	}
	rows, err := res.RowsAffected()
	if err == nil && rows == 0 {
		return errors.New("channel group permission not found")
	}
	return nil
}

func (s *PostgresStore) ListChannelGroupPermissions(ctx context.Context, orgID string, groupID string) ([]domain.ChannelGroupPermission, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	if orgID != TenantFromContext(ctx).OrganizationID {
		err := errors.New("organization mismatch")
		return nil, err
	}

	query := `
	SELECT cgp.id, cgp.channel_group_id::text, cgp.user_id::text, cgp.group_role,
	       COALESCE(u.email, ''), COALESCE(u.full_name, ''),
	       cgp.created_at::text, cgp.updated_at::text
	FROM channel_group_permissions cgp
	JOIN channel_groups cg ON cg.id = cgp.channel_group_id
	LEFT JOIN users u ON u.id = cgp.user_id
	WHERE cgp.channel_group_id = $1 AND cg.organization_id = $2
	ORDER BY cgp.created_at ASC;`

	rows, err := s.db.QueryContext(ctx, query, groupID, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var perms []domain.ChannelGroupPermission
	for rows.Next() {
		var p domain.ChannelGroupPermission
		var roleStr, createdStr, updatedStr string
		if err := rows.Scan(
			&p.ID, &p.ChannelGroupID, &p.UserID, &roleStr,
			&p.UserEmail, &p.UserFullName,
			&createdStr, &updatedStr,
		); err != nil {
			return nil, err
		}
		p.GroupRole = domain.GroupRole(roleStr)
		p.CreatedAt = parsePGTime(createdStr)
		p.UpdatedAt = parsePGTime(updatedStr)
		perms = append(perms, p)
	}
	return perms, nil
}

func (s *PostgresStore) GetUserChannelRoles(ctx context.Context, orgID string, userID string, channelID string) ([]domain.GroupRole, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	if orgID != TenantFromContext(ctx).OrganizationID {
		err := errors.New("organization mismatch")
		return nil, err
	}

	query := `
	SELECT cgp.group_role
	FROM channel_group_permissions cgp
	JOIN channel_group_items cgi ON cgi.channel_group_id = cgp.channel_group_id
	JOIN channel_groups cg ON cg.id = cgp.channel_group_id
	WHERE cg.organization_id = $1 AND cgp.user_id = $2 AND cgi.channel_id = $3;`

	rows, err := s.db.QueryContext(ctx, query, orgID, userID, channelID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var roles []domain.GroupRole
	for rows.Next() {
		var roleStr string
		if err := rows.Scan(&roleStr); err != nil {
			return nil, err
		}
		roles = append(roles, domain.GroupRole(roleStr))
	}
	return roles, nil
}

// ----------------------------------------------------------------------------
// Post Workflow & Approvals Implementation (Postgres)
// ----------------------------------------------------------------------------

func (s *PostgresStore) ReviewPost(ctx context.Context, postID string, reviewerID string, action domain.ApprovalAction, feedbackNote string) (*domain.Post, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}

	post, err := s.GetPostByID(ctx, postID)
	if err != nil {
		return nil, err
	}
	if !post.CanReview() {
		return nil, fmt.Errorf("post %s is not in reviewable state (status: %s)", postID, post.Status)
	}

	now := time.Now().UTC()
	if action == domain.ApprovalActionApproved {
		post.Approve(reviewerID, now)
	} else if action == domain.ApprovalActionRejected {
		post.Reject(reviewerID, feedbackNote, now)
	} else {
		return nil, fmt.Errorf("invalid approval action: %s", action)
	}
	newStatus, run := post.Status, ""
	if newStatus == domain.PostStatusQueued {
		run = domain.NewRunID()
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	result, err := tx.ExecContext(ctx, "UPDATE posts SET status=$1,reviewed_by=$2,reviewed_at=NOW(),rejection_note=$3,publish_run=COALESCE(NULLIF($6,''),publish_run),updated_at=NOW() WHERE id=$4 AND organization_id=$5 AND status='PENDING_APPROVAL'", newStatus, reviewerID, feedbackNote, postID, TenantFromContext(ctx).OrganizationID, run)
	if err = affected(result, err); err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO post_approvals(post_id,reviewer_id,action,note,created_at) VALUES($1,$2,$3,$4,NOW())", postID, reviewerID, string(action), feedbackNote); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}

	return s.GetPostByID(ctx, postID)
}

func (s *PostgresStore) ListPostApprovals(ctx context.Context, postID string) ([]domain.PostApproval, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	if _, err := s.GetPostByID(ctx, postID); err != nil {
		return nil, err
	}

	query := `
	SELECT pa.id, pa.post_id::text, pa.reviewer_id::text, COALESCE(u.full_name, COALESCE(u.email, '')),
	       pa.action, pa.note, pa.created_at::text
	FROM post_approvals pa
	LEFT JOIN users u ON u.id = pa.reviewer_id
	WHERE pa.post_id = $1
	ORDER BY pa.created_at ASC;`

	rows, err := s.db.QueryContext(ctx, query, postID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var list []domain.PostApproval
	for rows.Next() {
		var a domain.PostApproval
		var actionStr, createdStr string
		if err := rows.Scan(
			&a.ID, &a.PostID, &a.ReviewerID, &a.ReviewerName,
			&actionStr, &a.Note, &createdStr,
		); err != nil {
			return nil, err
		}
		a.Action = domain.ApprovalAction(actionStr)
		a.CreatedAt = parsePGTime(createdStr)
		list = append(list, a)
	}
	return list, nil
}

// ----------------------------------------------------------------------------
// Audit Logs & Media Assets Implementation (Postgres)
// ----------------------------------------------------------------------------

func (s *PostgresStore) InsertAuditLog(ctx context.Context, log *domain.AuditLog) error {
	if log.OrganizationID == "" {
		log.OrganizationID = TenantFromContext(ctx).OrganizationID
	}
	if len(log.Details) == 0 {
		log.Details = json.RawMessage("{}")
	}

	var userIDArg any
	if log.UserID != nil && *log.UserID != "" {
		userIDArg = *log.UserID
	}

	query := `
	INSERT INTO audit_logs (id, organization_id, user_id, action, entity_type, entity_id, details, ip_address, created_at)
	VALUES (COALESCE(NULLIF($1, '')::uuid, gen_random_uuid()), $2, $3, $4, $5, $6, $7::jsonb, $8, NOW())
	RETURNING id, created_at::text;`

	var createdStr string
	err := s.db.QueryRowContext(
		ctx, query,
		log.ID, log.OrganizationID, userIDArg, log.Action, log.EntityType, log.EntityID, string(log.Details), log.IPAddress,
	).Scan(&log.ID, &createdStr)
	if err != nil {
		return err
	}
	log.CreatedAt = parsePGTime(createdStr)
	return nil
}

func (s *PostgresStore) ListAuditLogs(ctx context.Context, orgID string, limit int) ([]domain.AuditLog, error) {
	if limit <= 0 || limit > 500 {
		limit = 50
	}

	query := `
	SELECT id, organization_id::text, COALESCE(user_id::text, ''), action, entity_type, entity_id, details::text, ip_address, created_at::text
	FROM audit_logs
	WHERE organization_id = $1
	ORDER BY created_at DESC
	LIMIT $2;`

	rows, err := s.db.QueryContext(ctx, query, orgID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var logs []domain.AuditLog
	for rows.Next() {
		var l domain.AuditLog
		var userIDStr, detailsStr, createdStr string
		if err := rows.Scan(
			&l.ID, &l.OrganizationID, &userIDStr, &l.Action, &l.EntityType, &l.EntityID,
			&detailsStr, &l.IPAddress, &createdStr,
		); err != nil {
			return nil, err
		}
		if userIDStr != "" {
			l.UserID = &userIDStr
		}
		l.Details = json.RawMessage(detailsStr)
		l.CreatedAt = parsePGTime(createdStr)
		logs = append(logs, l)
	}
	return logs, nil
}

func (s *PostgresStore) InsertPublishLog(ctx context.Context, l *domain.PublishLog) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	if _, err := s.GetPostByID(ctx, l.PostID); err != nil {
		return err
	}

	query := `
	INSERT INTO publish_logs (
		post_id, channel_id, attempt_number, action, http_status,
		error_code, error_subcode, request_summary, response_body, duration_ms
	) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10);`

	_, err := s.db.ExecContext(
		ctx, query,
		l.PostID, l.ChannelID, l.AttemptNumber, l.Action, l.HTTPStatus,
		l.ErrorCode, l.ErrorSubcode, l.RequestSummary, l.ResponseBody, l.DurationMs,
	)
	return err
}

func (s *PostgresStore) ListPublishLogsByPost(ctx context.Context, postID string) ([]domain.PublishLog, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	if _, err := s.GetPostByID(ctx, postID); err != nil {
		return nil, err
	}

	query := `
	SELECT id, post_id, channel_id, attempt_number::text, action, http_status::text,
	       error_code::text, error_subcode::text, request_summary, response_body,
	       duration_ms::text, created_at::text
	FROM publish_logs
	WHERE post_id = $1
	ORDER BY created_at DESC;`

	rows, err := s.db.QueryContext(ctx, query, postID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var logs []domain.PublishLog
	for rows.Next() {
		var l domain.PublishLog
		var attStr, httpStr, errStr, subStr, durStr, createdStr string
		if err := rows.Scan(
			&l.ID, &l.PostID, &l.ChannelID, &attStr, &l.Action, &httpStr,
			&errStr, &subStr, &l.RequestSummary, &l.ResponseBody, &durStr, &createdStr,
		); err != nil {
			return nil, err
		}
		l.AttemptNumber, _ = strconv.Atoi(attStr)
		l.HTTPStatus, _ = strconv.Atoi(httpStr)
		l.ErrorCode, _ = strconv.Atoi(errStr)
		l.ErrorSubcode, _ = strconv.Atoi(subStr)
		l.DurationMs, _ = strconv.ParseInt(durStr, 10, 64)
		l.CreatedAt = parsePGTime(createdStr)
		logs = append(logs, l)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return logs, nil
}

func (s *PostgresStore) CreateMediaAsset(ctx context.Context, asset *domain.MediaAsset) (*domain.MediaAsset, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	if asset.OrganizationID != "" && asset.OrganizationID != TenantFromContext(ctx).OrganizationID {
		err := errors.New("organization mismatch")
		return nil, err
	}

	if asset.OrganizationID == "" {
		asset.OrganizationID = TenantFromContext(ctx).OrganizationID
	}

	query := `
	INSERT INTO media_assets (organization_id, file_name, storage_key, public_url, mime_type, file_size_bytes, duration_seconds)
	VALUES ($1, $2, $3, $4, $5, $6, $7)
	RETURNING id, created_at::text;`

	var createdStr string
	err := s.db.QueryRowContext(
		ctx, query,
		asset.OrganizationID, asset.FileName, asset.StorageKey, asset.PublicURL, asset.MimeType, asset.FileSizeBytes, asset.DurationSeconds,
	).Scan(&asset.ID, &createdStr)
	if err != nil {
		return nil, err
	}
	asset.CreatedAt = parsePGTime(createdStr)
	return asset, nil
}

// waitingPost is Post.WaitingUntil in SQL: such a post is planned, it has not failed.
const waitingPost = "status = 'FAILED' AND last_error_code = 429 AND next_retry_at IS NOT NULL"

func (s *PostgresStore) GetSystemStats(ctx context.Context) (*domain.SystemStats, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}

	stats := &domain.SystemStats{}
	orgID := TenantFromContext(ctx).OrganizationID

	var totalChannels, activeChannels, sched, queued, pub, failed, pending, rejected string
	query := `
	SELECT
		(SELECT COUNT(*)::text FROM channels WHERE organization_id = $1),
		(SELECT COUNT(*)::text FROM channels WHERE organization_id = $1 AND token_status = 'ACTIVE' AND is_active = TRUE),
		(SELECT COUNT(*)::text FROM posts WHERE organization_id = $1 AND (status = 'SCHEDULED' OR (` + waitingPost + `))),
		(SELECT COUNT(*)::text FROM posts WHERE organization_id = $1 AND status IN ('QUEUED', 'PROCESSING', 'AWAITING_PLATFORM')),
		(SELECT COUNT(*)::text FROM posts WHERE organization_id = $1 AND status = 'PUBLISHED'),
		(SELECT COUNT(*)::text FROM posts WHERE organization_id = $1 AND status = 'FAILED' AND NOT (` + waitingPost + `)),
		(SELECT COUNT(*)::text FROM posts WHERE organization_id = $1 AND status = 'PENDING_APPROVAL'),
		(SELECT COUNT(*)::text FROM posts WHERE organization_id = $1 AND status = 'REJECTED');`

	if err := s.db.QueryRowContext(ctx, query, orgID).Scan(&totalChannels, &activeChannels, &sched, &queued, &pub, &failed, &pending, &rejected); err != nil {
		return stats, err
	}
	stats.TotalChannels, _ = strconv.Atoi(totalChannels)
	stats.ActiveChannels, _ = strconv.Atoi(activeChannels)
	stats.ScheduledPosts, _ = strconv.Atoi(sched)
	stats.QueuedPosts, _ = strconv.Atoi(queued)
	stats.PublishedPosts, _ = strconv.Atoi(pub)
	stats.FailedPosts, _ = strconv.Atoi(failed)
	stats.PendingApprovalPosts, _ = strconv.Atoi(pending)
	stats.RejectedPosts, _ = strconv.Atoi(rejected)
	return stats, nil
}

func updatedAtOrCreated(updated, created string) string {
	if updated != "" {
		return updated
	}
	return created
}

func parsePGTime(raw string) time.Time {
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999-07",
		"2006-01-02 15:04:05.999999-07",
		"2006-01-02 15:04:05-07",
		"2006-01-02 15:04:05",
	}
	for _, l := range layouts {
		if t, err := time.Parse(l, raw); err == nil {
			return t.UTC()
		}
	}
	return time.Now().UTC()
}

// ============================================================================
// InMemoryStore: Used for unit testing and offline execution
// ============================================================================

type oauthState struct {
	OrgID, UserID string
	Expires       time.Time
}

type InMemoryStore struct {
	oauth                   *memOAuth        // OAuth connector tables (oauth_store.go)
	uploadTickets           memUploadTickets // upload_ticket_store.go
	oauthStates             map[string]oauthState
	mu                      sync.RWMutex
	users                   map[string]*domain.User
	usersByEmail            map[string]string // email -> user.ID
	identities              map[string]string // provider\x00providerUserID -> user.ID
	organizations           map[string]*domain.Organization
	members                 map[string]*domain.OrganizationMember     // member.ID -> member
	invitations             map[string]*domain.OrganizationInvitation // token_hash -> invitation
	channelGroups           map[string]*domain.ChannelGroup           // group.ID -> group
	channelGroupItems       map[string][]string                       // group.ID -> []channel.ID
	channelGroupPermissions map[string]*domain.ChannelGroupPermission // perm.ID -> perm
	channels                map[string]*domain.Channel
	credentialLocks         map[string]chan struct{} // channel.ID -> one-slot credential lock
	connections             map[string]*domain.ChannelConnection
	posts                   map[string]*domain.Post
	awaiting                map[string]*awaiting // post id -> its row in AWAITING_PLATFORM
	batches                 map[string]*domain.PostBatch
	library                 map[string]*domain.LibraryItem
	libraryComments         map[string][]domain.PostComment  // library item ID -> comment templates
	postApprovals           map[string][]domain.PostApproval // post.ID -> []PostApproval
	logs                    map[string][]domain.PublishLog
	media                   map[string]*domain.MediaAsset
	auditLogs               map[string][]domain.AuditLog       // orgID -> []AuditLog
	dailyStats              map[string]domain.ChannelDailyStat // channelID|date -> snapshot
	postStats               map[string]domain.PostStat         // post.ID -> latest engagement
	ownedMediaBase          string                             // see PostgresStore.ownedMediaBase
}

func NewInMemoryStore() *InMemoryStore {
	now := time.Now().UTC()
	s := &InMemoryStore{
		users:                   make(map[string]*domain.User),
		usersByEmail:            make(map[string]string),
		identities:              make(map[string]string),
		organizations:           make(map[string]*domain.Organization),
		members:                 make(map[string]*domain.OrganizationMember),
		invitations:             make(map[string]*domain.OrganizationInvitation),
		channelGroups:           make(map[string]*domain.ChannelGroup),
		channelGroupItems:       make(map[string][]string),
		channelGroupPermissions: make(map[string]*domain.ChannelGroupPermission),
		channels:                make(map[string]*domain.Channel),
		libraryComments:         make(map[string][]domain.PostComment),
		posts:                   make(map[string]*domain.Post),
		awaiting:                make(map[string]*awaiting),
		batches:                 make(map[string]*domain.PostBatch),
		library:                 make(map[string]*domain.LibraryItem),
		postApprovals:           make(map[string][]domain.PostApproval),
		logs:                    make(map[string][]domain.PublishLog),
		media:                   make(map[string]*domain.MediaAsset),
		auditLogs:               make(map[string][]domain.AuditLog),
	}

	// Seed default user
	defaultUser := &domain.User{
		ID:        domain.DefaultUserID,
		Email:     "admin@postpilot.local",
		FullName:  "System Admin",
		IsActive:  true,
		CreatedAt: now,
		UpdatedAt: now,
	}
	s.users[defaultUser.ID] = defaultUser
	s.usersByEmail[defaultUser.Email] = defaultUser.ID

	// Seed default workspace / organization
	defaultOrg := &domain.Organization{
		ID:        domain.DefaultOrganizationID,
		Name:      "Default Workspace",
		Slug:      "default-workspace",
		CreatedAt: now,
		UpdatedAt: now,
	}
	s.organizations[defaultOrg.ID] = defaultOrg

	// Seed default organization member (Owner)
	defaultMember := &domain.OrganizationMember{
		ID:             domain.DefaultUserID,
		OrganizationID: domain.DefaultOrganizationID,
		UserID:         domain.DefaultUserID,
		OrgRole:        domain.OrgRoleOwner,
		UserEmail:      defaultUser.Email,
		UserFullName:   defaultUser.FullName,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	s.members[defaultMember.ID] = defaultMember

	return s
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s-%s-%s-%s-%s",
		hex.EncodeToString(b[0:4]),
		hex.EncodeToString(b[4:6]),
		hex.EncodeToString(b[6:8]),
		hex.EncodeToString(b[8:10]),
		hex.EncodeToString(b[10:16]),
	)
}

func (m *InMemoryStore) enrichChannelGroups(c *domain.Channel) {
	if conn := m.connections[c.ConnectionID]; conn != nil {
		c.ConnectedAccountID, c.ConnectedAccountName, c.ConnectedByUserID = conn.AccountID, conn.AccountName, conn.ConnectedByUserID
	}
	c.GroupIDs = nil
	c.GroupNames = nil
	for groupID, channelIDs := range m.channelGroupItems {
		for _, chID := range channelIDs {
			if chID == c.ID {
				if g, ok := m.channelGroups[groupID]; ok {
					c.GroupIDs = append(c.GroupIDs, g.ID)
					c.GroupNames = append(c.GroupNames, g.Name)
				}
				break
			}
		}
	}
}

func (m *InMemoryStore) UpsertChannel(ctx context.Context, channel *domain.Channel) (*domain.Channel, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	if channel.OrganizationID != "" && channel.OrganizationID != TenantFromContext(ctx).OrganizationID {
		err := errors.New("organization mismatch")
		return nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	channel.Platform = domain.NormalizePlatform(channel.Platform)
	if channel.OrganizationID == "" {
		channel.OrganizationID = TenantFromContext(ctx).OrganizationID
	}
	channel.TokenExpiresAt, channel.RefreshTokenExpiresAt = storedTime(channel.TokenExpiresAt), storedTime(channel.RefreshTokenExpiresAt)

	for _, existing := range m.channels {
		if existing.OrganizationID == channel.OrganizationID &&
			existing.Platform == channel.Platform &&
			existing.ExternalID == channel.ExternalID {
			existing.Name = channel.Name
			existing.Category = channel.Category
			existing.EncryptedAccessToken = channel.EncryptedAccessToken
			existing.TokenExpiresAt = channel.TokenExpiresAt
			existing.EncryptedRefreshToken = channel.EncryptedRefreshToken
			existing.RefreshTokenExpiresAt = channel.RefreshTokenExpiresAt
			existing.TokenStatus = channel.TokenStatus
			existing.IsActive = channel.IsActive
			if channel.ConnectionID != "" {
				existing.ConnectionID = channel.ConnectionID
			}
			existing.UpdatedAt = time.Now().UTC()
			cp := *existing
			m.enrichChannelGroups(&cp)
			return &cp, nil
		}
	}

	if channel.ID != "" {
		if _, exists := m.channels[channel.ID]; exists {
			return nil, errors.New("entity ID already exists")
		}
	}

	if channel.ID == "" {
		channel.ID = newUUID()
	}
	now := time.Now().UTC()
	channel.CreatedAt = now
	channel.UpdatedAt = now
	cp := *channel
	m.channels[cp.ID] = &cp
	m.enrichChannelGroups(&cp)
	return &cp, nil
}

func (m *InMemoryStore) UpsertConnection(ctx context.Context, c *domain.ChannelConnection) (*domain.ChannelConnection, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	orgID := TenantFromContext(ctx).OrganizationID
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.connections == nil {
		m.connections = map[string]*domain.ChannelConnection{}
	}
	c.Platform = domain.NormalizePlatform(c.Platform)
	for _, existing := range m.connections {
		if existing.OrganizationID == orgID && existing.Platform == c.Platform && existing.AccountID == c.AccountID {
			existing.AccountName, existing.ConnectedByUserID, existing.UpdatedAt = c.AccountName, c.ConnectedByUserID, time.Now().UTC()
			cp := *existing
			return &cp, nil
		}
	}
	now := time.Now().UTC()
	cp := *c
	cp.ID, cp.OrganizationID, cp.CreatedAt, cp.UpdatedAt = newUUID(), orgID, now, now
	m.connections[cp.ID] = &cp
	out := cp
	return &out, nil
}

func (m *InMemoryStore) ListConnections(ctx context.Context) ([]domain.ChannelConnection, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	orgID := TenantFromContext(ctx).OrganizationID
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []domain.ChannelConnection
	for _, conn := range m.connections {
		if conn.OrganizationID != orgID {
			continue
		}
		cp := *conn
		cp.PageNames = []string{}
		for _, ch := range m.channels {
			if ch.ConnectionID != conn.ID {
				continue
			}
			cp.PageCount++
			cp.PageNames = append(cp.PageNames, ch.Name)
			if ch.TokenStatus == domain.TokenStatusActive && ch.IsActive {
				cp.ActivePageCount++
			}
			if ch.TokenStatus == domain.TokenStatusExpired {
				cp.ExpiredPageCount++
			}
		}
		cp.Status = domain.ConnectionStatus(cp.PageCount, cp.ExpiredPageCount)
		out = append(out, cp)
	}
	return out, nil
}

func (m *InMemoryStore) FindChannelOrganization(ctx context.Context, platform domain.PlatformType, externalID string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, ch := range m.channels {
		if ch.Platform == domain.NormalizePlatform(platform) && ch.ExternalID == externalID {
			return ch.OrganizationID, nil
		}
	}
	return "", nil
}

func (m *InMemoryStore) ListChannels(ctx context.Context) ([]domain.Channel, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	orgID := TenantFromContext(ctx).OrganizationID
	out := make([]domain.Channel, 0)
	for _, c := range m.channels {
		if c.OrganizationID == orgID {
			cp := *c
			m.enrichChannelGroups(&cp)
			out = append(out, cp)
		}
	}
	return out, nil
}

func (m *InMemoryStore) GetChannelByID(ctx context.Context, id string) (*domain.Channel, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	c, ok := m.channels[id]
	if !ok || c.OrganizationID != TenantFromContext(ctx).OrganizationID {
		return nil, errors.New("channel not found")
	}
	tc := TenantFromContext(ctx)
	if tc != nil && tc.OrganizationID != "" && c.OrganizationID != tc.OrganizationID {
		return nil, errors.New("channel not found")
	}
	cp := *c
	m.enrichChannelGroups(&cp)
	return &cp, nil
}

func (m *InMemoryStore) DeleteChannel(ctx context.Context, id string) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	c, ok := m.channels[id]
	if !ok || c.OrganizationID != TenantFromContext(ctx).OrganizationID {
		return errors.New("channel not found")
	}
	tc := TenantFromContext(ctx)
	if tc != nil && tc.OrganizationID != "" && c.OrganizationID != tc.OrganizationID {
		return errors.New("channel not found")
	}

	m.deleteChannel(c)
	return nil
}

// deleteChannel removes what the foreign keys of PostgreSQL remove. The caller holds the lock.
func (m *InMemoryStore) deleteChannel(c *domain.Channel) {
	id := c.ID
	delete(m.channels, id)

	for postID, post := range m.posts {
		if post.ChannelID == id {
			delete(m.posts, postID)
			delete(m.awaiting, postID)
		}
	}
	for _, item := range m.library { // mirrors library_items.channel_id ON DELETE SET NULL
		if item.ChannelID == id && item.OrganizationID == c.OrganizationID {
			item.ChannelID = ""
		}
	}
	for groupID, items := range m.channelGroupItems {
		var filtered []string
		for _, item := range items {
			if item != id {
				filtered = append(filtered, item)
			}
		}
		m.channelGroupItems[groupID] = filtered
	}
}

func (m *InMemoryStore) UpdateChannelTokenStatus(ctx context.Context, id string, status string, checkedAt time.Time) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	c, ok := m.channels[id]
	if !ok || c.OrganizationID != TenantFromContext(ctx).OrganizationID {
		return errors.New("channel not found")
	}
	c.TokenStatus = status
	c.LastCheckedAt = &checkedAt
	c.UpdatedAt = time.Now().UTC()
	return nil
}

func (m *InMemoryStore) UpdateChannelRateLimit(ctx context.Context, id string, usage domain.RateLimitUsage) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	c, ok := m.channels[id]
	if !ok || c.OrganizationID != TenantFromContext(ctx).OrganizationID {
		return errors.New("channel not found")
	}
	c.RateLimitCallCount = usage.CallCount
	c.RateLimitTotalTime = usage.TotalTime
	c.RateLimitTotalCPU = usage.TotalCPUTime
	c.UpdatedAt = time.Now().UTC()
	return nil
}

func (m *InMemoryStore) CreatePost(ctx context.Context, post *domain.Post) (*domain.Post, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	tc := TenantFromContext(ctx)
	if post.OrganizationID != "" && post.OrganizationID != tc.OrganizationID {
		return nil, errors.New("organization mismatch")
	}
	if _, err := m.GetChannelByID(ctx, post.ChannelID); err != nil {
		return nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	return m.insertPostLocked(post, tc, time.Now().UTC())
}

func (m *InMemoryStore) GetPostByID(ctx context.Context, id string) (*domain.Post, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	p, ok := m.posts[id]
	if !ok || p.OrganizationID != TenantFromContext(ctx).OrganizationID {
		return nil, domain.ErrPostNotFound
	}
	cp := m.enrichPost(p)
	return &cp, nil
}

// ListPosts keeps the historical status/limit listing on top of QueryPosts (parity with PostgresStore).
func (m *InMemoryStore) ListPosts(ctx context.Context, statusFilter string, limit int) ([]domain.Post, error) {
	return m.QueryPosts(ctx, listPostsQuery(statusFilter, limit))
}

// ClaimDuePosts implements Tenant-Fair Scheduling for InMemoryStore.
func (m *InMemoryStore) ClaimDuePosts(ctx context.Context, now time.Time, batchSize int) ([]domain.Post, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	byOrg := make(map[string][]*domain.Post)
	for _, p := range m.posts {
		if p.OrganizationID != TenantFromContext(ctx).OrganizationID {
			continue
		}
		isDueScheduled := p.Status == domain.PostStatusScheduled && !p.ScheduledAt.After(now)
		isDueRetry := p.Status == domain.PostStatusFailed && p.RetryCount < p.MaxRetries && p.NextRetryAt != nil && !p.NextRetryAt.After(now)
		if isDueScheduled || isDueRetry {
			byOrg[p.OrganizationID] = append(byOrg[p.OrganizationID], p)
		}
	}

	dueSince := func(p *domain.Post) time.Time {
		if p.Status == domain.PostStatusFailed {
			return *p.NextRetryAt
		}
		return p.ScheduledAt
	}
	orgKeys := make([]string, 0, len(byOrg))
	for orgID, list := range byOrg {
		orgKeys = append(orgKeys, orgID)
		sort.Slice(list, func(i, j int) bool {
			return cmp.Or(dueSince(list[i]).Compare(dueSince(list[j])), list[i].ScheduledAt.Compare(list[j].ScheduledAt)) < 0
		})
	}
	sort.Strings(orgKeys)

	var claimed []domain.Post
	maxLen := 0
	for _, list := range byOrg {
		if len(list) > maxLen {
			maxLen = len(list)
		}
	}

	// Interleave round-robin across tenants
	for idx := 0; idx < maxLen && len(claimed) < batchSize; idx++ {
		for _, orgID := range orgKeys {
			list := byOrg[orgID]
			if idx < len(list) && len(claimed) < batchSize {
				p := list[idx]
				p.Status = domain.PostStatusQueued
				p.PublishRun = domain.NewRunID()
				p.UpdatedAt = time.Now().UTC()
				claimed = append(claimed, *p)
			}
		}
	}

	return claimed, nil
}

func (m *InMemoryStore) CancelPost(ctx context.Context, postID string) error {
	return m.cancelPost(ctx, postID, (*domain.Post).CanCancel)
}

func (m *InMemoryStore) UnschedulePost(ctx context.Context, postID string) error {
	return m.cancelPost(ctx, postID, (*domain.Post).CanUnschedule)
}

func (m *InMemoryStore) cancelPost(ctx context.Context, postID string, allowed func(*domain.Post) bool) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	p, err := m.ownPostLocked(ctx, postID)
	if err != nil {
		return err
	}
	if !allowed(p) {
		return fmt.Errorf("post %s cannot be cancelled (status: %s)", postID, p.Status)
	}
	p.Status, p.EncryptedPublishHandle, p.UpdatedAt = domain.PostStatusCancelled, "", time.Now().UTC()
	return nil
}

// ----------------------------------------------------------------------------
// Users Implementation (InMemory)
// ----------------------------------------------------------------------------

func (m *InMemoryStore) CreateUser(ctx context.Context, u *domain.User) (*domain.User, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	lower := strings.ToLower(u.Email)
	if _, exists := m.usersByEmail[lower]; exists {
		return nil, fmt.Errorf("user with email %s already exists", u.Email)
	}
	if u.ID == "" {
		u.ID = newUUID()
	}
	now := time.Now().UTC()
	u.CreatedAt = now
	u.UpdatedAt = now
	cp := *u
	m.users[cp.ID] = &cp
	m.usersByEmail[lower] = cp.ID
	return &cp, nil
}

func (m *InMemoryStore) GetUserByEmail(ctx context.Context, email string) (*domain.User, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	id, ok := m.usersByEmail[strings.ToLower(email)]
	if !ok {
		return nil, errors.New("user not found")
	}
	cp := *m.users[id]
	return &cp, nil
}

func (m *InMemoryStore) GetUserByID(ctx context.Context, id string) (*domain.User, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	u, ok := m.users[id]
	if !ok {
		return nil, errors.New("user not found")
	}
	cp := *u
	return &cp, nil
}

// ----------------------------------------------------------------------------
// Organizations & Members Implementation (InMemory)
// ----------------------------------------------------------------------------

func (m *InMemoryStore) CreateOrganization(ctx context.Context, org *domain.Organization, ownerUserID string) (*domain.Organization, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if org.ID == "" {
		org.ID = newUUID()
	}
	now := time.Now().UTC()
	org.CreatedAt = now
	org.UpdatedAt = now
	cp := *org
	m.organizations[cp.ID] = &cp

	if ownerUserID != "" {
		mem := &domain.OrganizationMember{
			ID:             newUUID(),
			OrganizationID: cp.ID,
			UserID:         ownerUserID,
			OrgRole:        domain.OrgRoleOwner,
			CreatedAt:      now,
			UpdatedAt:      now,
		}
		if u, ok := m.users[ownerUserID]; ok {
			mem.UserEmail = u.Email
			mem.UserFullName = u.FullName
		}
		m.members[mem.ID] = mem
	}

	return &cp, nil
}

func (m *InMemoryStore) GetOrganizationByID(ctx context.Context, id string) (*domain.Organization, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	org, ok := m.organizations[id]
	if !ok {
		return nil, errors.New("organization not found")
	}
	cp := *org
	return &cp, nil
}

func (m *InMemoryStore) ListUserOrganizations(ctx context.Context, userID string) ([]domain.Organization, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	seen := make(map[string]bool)
	var out []domain.Organization
	for _, mem := range m.members {
		if mem.UserID == userID {
			if org, ok := m.organizations[mem.OrganizationID]; ok && !seen[org.ID] {
				seen[org.ID] = true
				out = append(out, *org)
			}
		}
	}
	return out, nil
}

func (m *InMemoryStore) ListOrganizationMembers(ctx context.Context, orgID string) ([]domain.OrganizationMember, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	var out []domain.OrganizationMember
	for _, mem := range m.members {
		if mem.OrganizationID == orgID {
			cp := *mem
			if u, ok := m.users[cp.UserID]; ok {
				cp.UserEmail = u.Email
				cp.UserFullName = u.FullName
			}
			out = append(out, cp)
		}
	}
	return out, nil
}

func (m *InMemoryStore) AddOrganizationMember(ctx context.Context, mem *domain.OrganizationMember) (*domain.OrganizationMember, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if mem.OrgRole != domain.OrgRoleOwner && m.isOnlyOwnerLocked(mem.OrganizationID, mem.UserID) {
		return nil, domain.ErrLastOwner
	}

	now := time.Now().UTC()
	for _, existing := range m.members {
		if existing.OrganizationID == mem.OrganizationID && existing.UserID == mem.UserID {
			existing.OrgRole = mem.OrgRole
			existing.UpdatedAt = now
			cp := *existing
			if u, ok := m.users[cp.UserID]; ok {
				cp.UserEmail = u.Email
				cp.UserFullName = u.FullName
			}
			return &cp, nil
		}
	}

	if mem.ID == "" {
		mem.ID = newUUID()
	}
	mem.CreatedAt = now
	mem.UpdatedAt = now
	cp := *mem
	if u, ok := m.users[cp.UserID]; ok {
		cp.UserEmail = u.Email
		cp.UserFullName = u.FullName
	}
	m.members[cp.ID] = &cp
	return &cp, nil
}

func (m *InMemoryStore) UpdateOrganizationMemberRole(ctx context.Context, orgID string, memberID string, newRole domain.OrgRole) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	for _, mem := range m.members {
		if mem.OrganizationID == orgID && (mem.ID == memberID || mem.UserID == memberID) {
			mem.OrgRole = newRole
			mem.UpdatedAt = time.Now().UTC()
			return nil
		}
	}
	return errors.New("organization member not found")
}

func (m *InMemoryStore) RemoveOrganizationMember(ctx context.Context, orgID string, memberID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	for id, mem := range m.members {
		if mem.OrganizationID == orgID && (mem.ID == memberID || mem.UserID == memberID) {
			if m.isOnlyOwnerLocked(orgID, mem.UserID) {
				return domain.ErrLastOwner
			}
			delete(m.members, id)
			return nil
		}
	}
	return errors.New("organization member not found")
}

func (m *InMemoryStore) CreateInvitation(ctx context.Context, inv *domain.OrganizationInvitation) (*domain.OrganizationInvitation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if inv.OrganizationID == "" {
		inv.OrganizationID = TenantFromContext(ctx).OrganizationID
	}
	if inv.ID == "" {
		inv.ID = newUUID()
	}
	if inv.ExpiresAt.IsZero() {
		inv.ExpiresAt = time.Now().UTC().Add(7 * 24 * time.Hour)
	}
	inv.CreatedAt = time.Now().UTC()
	cp := *inv
	m.invitations[cp.TokenHash] = &cp
	return &cp, nil
}

func (m *InMemoryStore) GetInvitationByToken(ctx context.Context, token string) (*domain.OrganizationInvitation, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	inv, ok := m.invitations[token]
	if !ok {
		return nil, errors.New("invitation not found")
	}
	cp := *inv
	return &cp, nil
}

func (m *InMemoryStore) AcceptInvitation(ctx context.Context, token string, userID string) (*domain.OrganizationMember, error) {
	m.mu.Lock()
	inv, ok := m.invitations[token]
	if !ok {
		m.mu.Unlock()
		return nil, errors.New("invitation not found")
	}
	if inv.AcceptedAt != nil {
		m.mu.Unlock()
		return nil, errors.New("invitation has already been accepted")
	}
	if inv.ExpiresAt.Before(time.Now().UTC()) {
		m.mu.Unlock()
		return nil, errors.New("invitation has expired")
	}

	now := time.Now().UTC()
	inv.AcceptedAt = &now
	orgID := inv.OrganizationID
	role := inv.OrgRole
	m.mu.Unlock()

	return m.AddOrganizationMember(ctx, &domain.OrganizationMember{
		OrganizationID: orgID,
		UserID:         userID,
		OrgRole:        role,
	})
}

// ----------------------------------------------------------------------------
// Channel Groups & Permissions Implementation (InMemory)
// ----------------------------------------------------------------------------

func (m *InMemoryStore) CreateChannelGroup(ctx context.Context, g *domain.ChannelGroup) (*domain.ChannelGroup, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	if g.OrganizationID != "" && g.OrganizationID != TenantFromContext(ctx).OrganizationID {
		err := errors.New("organization mismatch")
		return nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if g.OrganizationID == "" {
		g.OrganizationID = TenantFromContext(ctx).OrganizationID
	}
	if g.ID != "" {
		if _, exists := m.channelGroups[g.ID]; exists {
			return nil, errors.New("entity ID already exists")
		}
	}

	if g.ID == "" {
		g.ID = newUUID()
	}
	now := time.Now().UTC()
	g.CreatedAt = now
	g.UpdatedAt = now
	cp := *g
	m.channelGroups[cp.ID] = &cp
	return &cp, nil
}

func (m *InMemoryStore) ListChannelGroups(ctx context.Context, orgID string) ([]domain.ChannelGroup, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	if orgID != TenantFromContext(ctx).OrganizationID {
		err := errors.New("organization mismatch")
		return nil, err
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	var out []domain.ChannelGroup
	for _, g := range m.channelGroups {
		if g.OrganizationID == orgID {
			cp := *g
			cp.ChannelCount = len(m.channelGroupItems[g.ID])
			permCount := 0
			for _, p := range m.channelGroupPermissions {
				if p.ChannelGroupID == g.ID {
					permCount++
				}
			}
			cp.MemberCount = permCount
			out = append(out, cp)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out, nil
}

func (m *InMemoryStore) GetChannelGroupByID(ctx context.Context, orgID string, groupID string) (*domain.ChannelGroup, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	if orgID != TenantFromContext(ctx).OrganizationID {
		err := errors.New("organization mismatch")
		return nil, err
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	g, ok := m.channelGroups[groupID]
	if !ok || g.OrganizationID != orgID {
		return nil, errors.New("channel group not found")
	}
	cp := *g
	chIDs := m.channelGroupItems[groupID]
	for _, chID := range chIDs {
		if ch, exists := m.channels[chID]; exists {
			chCopy := *ch
			m.enrichChannelGroups(&chCopy)
			cp.Channels = append(cp.Channels, chCopy)
		}
	}
	cp.ChannelCount = len(cp.Channels)
	permCount := 0
	for _, p := range m.channelGroupPermissions {
		if p.ChannelGroupID == groupID {
			permCount++
		}
	}
	cp.MemberCount = permCount
	return &cp, nil
}

func (m *InMemoryStore) DeleteChannelGroup(ctx context.Context, orgID string, groupID string) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	if orgID != TenantFromContext(ctx).OrganizationID {
		err := errors.New("organization mismatch")
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	g, ok := m.channelGroups[groupID]
	if !ok || g.OrganizationID != orgID {
		return errors.New("channel group not found")
	}
	delete(m.channelGroups, groupID)
	delete(m.channelGroupItems, groupID)
	for pID, p := range m.channelGroupPermissions {
		if p.ChannelGroupID == groupID {
			delete(m.channelGroupPermissions, pID)
		}
	}
	return nil
}

func (m *InMemoryStore) SetChannelGroupChannels(ctx context.Context, orgID string, groupID string, channelIDs []string) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	if orgID != TenantFromContext(ctx).OrganizationID {
		err := errors.New("organization mismatch")
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	g, ok := m.channelGroups[groupID]
	if !ok || g.OrganizationID != orgID {
		return errors.New("channel group not found")
	}
	for _, id := range channelIDs {
		ch, ok := m.channels[id]
		if !ok || ch.OrganizationID != orgID {
			return errors.New("channel not found")
		}
	}
	m.channelGroupItems[groupID] = append([]string(nil), channelIDs...)
	return nil
}

func (m *InMemoryStore) SetChannelGroupPermission(ctx context.Context, p *domain.ChannelGroupPermission) (*domain.ChannelGroupPermission, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}

	if _, err := m.GetChannelGroupByID(ctx, TenantFromContext(ctx).OrganizationID, p.ChannelGroupID); err != nil {
		return nil, err
	}
	members, err := m.ListOrganizationMembers(ctx, TenantFromContext(ctx).OrganizationID)
	if err != nil {
		return nil, err
	}
	found := false
	for _, member := range members {
		if member.UserID == p.UserID {
			found = true
		}
	}
	if !found {
		return nil, errors.New("user does not belong to organization")
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	now := time.Now().UTC()
	for _, existing := range m.channelGroupPermissions {
		if existing.ChannelGroupID == p.ChannelGroupID && existing.UserID == p.UserID {
			existing.GroupRole = p.GroupRole
			existing.UpdatedAt = now
			cp := *existing
			if u, ok := m.users[cp.UserID]; ok {
				cp.UserEmail = u.Email
				cp.UserFullName = u.FullName
			}
			return &cp, nil
		}
	}

	if p.ID == "" {
		p.ID = newUUID()
	}
	p.CreatedAt = now
	p.UpdatedAt = now
	cp := *p
	if u, ok := m.users[cp.UserID]; ok {
		cp.UserEmail = u.Email
		cp.UserFullName = u.FullName
	}
	m.channelGroupPermissions[cp.ID] = &cp
	return &cp, nil
}

func (m *InMemoryStore) DeleteChannelGroupPermission(ctx context.Context, orgID string, groupID string, memberID string) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	if orgID != TenantFromContext(ctx).OrganizationID {
		err := errors.New("organization mismatch")
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	g, ok := m.channelGroups[groupID]
	if !ok || g.OrganizationID != orgID {
		return errors.New("channel group not found")
	}

	for pID, perm := range m.channelGroupPermissions {
		if perm.ChannelGroupID == groupID && (perm.ID == memberID || perm.UserID == memberID) {
			delete(m.channelGroupPermissions, pID)
			return nil
		}
	}
	return errors.New("channel group permission not found")
}

func (m *InMemoryStore) ListChannelGroupPermissions(ctx context.Context, orgID string, groupID string) ([]domain.ChannelGroupPermission, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	if orgID != TenantFromContext(ctx).OrganizationID {
		err := errors.New("organization mismatch")
		return nil, err
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	g, ok := m.channelGroups[groupID]
	if !ok || g.OrganizationID != orgID {
		return nil, errors.New("channel group not found")
	}

	var out []domain.ChannelGroupPermission
	for _, p := range m.channelGroupPermissions {
		if p.ChannelGroupID == groupID {
			cp := *p
			if u, ok := m.users[cp.UserID]; ok {
				cp.UserEmail = u.Email
				cp.UserFullName = u.FullName
			}
			out = append(out, cp)
		}
	}
	return out, nil
}

func (m *InMemoryStore) GetUserChannelRoles(ctx context.Context, orgID string, userID string, channelID string) ([]domain.GroupRole, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	if orgID != TenantFromContext(ctx).OrganizationID {
		err := errors.New("organization mismatch")
		return nil, err
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	var roles []domain.GroupRole
	for groupID, chList := range m.channelGroupItems {
		g, ok := m.channelGroups[groupID]
		if !ok || g.OrganizationID != orgID {
			continue
		}
		hasChannel := false
		for _, chID := range chList {
			if chID == channelID {
				hasChannel = true
				break
			}
		}
		if !hasChannel {
			continue
		}

		for _, perm := range m.channelGroupPermissions {
			if perm.ChannelGroupID == groupID && perm.UserID == userID {
				roles = append(roles, perm.GroupRole)
			}
		}
	}
	return roles, nil
}

// ----------------------------------------------------------------------------
// Post Workflow & Approvals Implementation (InMemory)
// ----------------------------------------------------------------------------

func (m *InMemoryStore) ReviewPost(ctx context.Context, postID string, reviewerID string, action domain.ApprovalAction, feedbackNote string) (*domain.Post, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	p, ok := m.posts[postID]
	if !ok || p.OrganizationID != TenantFromContext(ctx).OrganizationID {
		return nil, errors.New("post not found")
	}
	if !p.CanReview() {
		return nil, fmt.Errorf("post %s is not in reviewable state (status: %s)", postID, p.Status)
	}

	now := time.Now().UTC()
	if action == domain.ApprovalActionApproved {
		p.Approve(reviewerID, now)
		if p.Status == domain.PostStatusQueued {
			p.PublishRun = domain.NewRunID()
		}
	} else if action == domain.ApprovalActionRejected {
		p.Reject(reviewerID, feedbackNote, now)
	} else {
		return nil, fmt.Errorf("invalid approval action: %s", action)
	}
	p.UpdatedAt = now

	approval := domain.PostApproval{
		ID:         newUUID(),
		PostID:     postID,
		ReviewerID: reviewerID,
		Action:     action,
		Note:       feedbackNote,
		CreatedAt:  now,
	}
	if u, ok := m.users[reviewerID]; ok {
		approval.ReviewerName = u.FullName
		if approval.ReviewerName == "" {
			approval.ReviewerName = u.Email
		}
	}
	m.postApprovals[postID] = append(m.postApprovals[postID], approval)

	cp := *p
	if ch, exists := m.channels[cp.ChannelID]; exists {
		cp.ChannelName = ch.Name
		cp.Platform = ch.Platform
		cp.ExternalChannelID = ch.ExternalID
	}
	return &cp, nil
}

func (m *InMemoryStore) ListPostApprovals(ctx context.Context, postID string) ([]domain.PostApproval, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	if _, err := m.GetPostByID(ctx, postID); err != nil {
		return nil, err
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	list := m.postApprovals[postID]
	out := make([]domain.PostApproval, len(list))
	for i, pa := range list {
		out[i] = pa
		if u, ok := m.users[pa.ReviewerID]; ok {
			out[i].ReviewerName = u.FullName
			if out[i].ReviewerName == "" {
				out[i].ReviewerName = u.Email
			}
		}
	}
	return out, nil
}

// ----------------------------------------------------------------------------
// Audit Logs & Media Assets Implementation (InMemory)
// ----------------------------------------------------------------------------

func (m *InMemoryStore) InsertAuditLog(ctx context.Context, log *domain.AuditLog) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if log.OrganizationID == "" {
		log.OrganizationID = TenantFromContext(ctx).OrganizationID
	}
	if log.ID == "" {
		log.ID = newUUID()
	}
	if len(log.Details) == 0 {
		log.Details = json.RawMessage("{}")
	}
	log.CreatedAt = time.Now().UTC()
	m.auditLogs[log.OrganizationID] = append(m.auditLogs[log.OrganizationID], *log)
	return nil
}

func (m *InMemoryStore) ListAuditLogs(ctx context.Context, orgID string, limit int) ([]domain.AuditLog, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if limit <= 0 || limit > 500 {
		limit = 50
	}
	logs := m.auditLogs[orgID]
	n := len(logs)
	out := make([]domain.AuditLog, 0, limit)
	for i := n - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, logs[i])
	}
	return out, nil
}

func (m *InMemoryStore) InsertPublishLog(ctx context.Context, l *domain.PublishLog) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	if _, err := m.GetPostByID(ctx, l.PostID); err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if l.ID == "" {
		l.ID = newUUID()
	}
	l.CreatedAt = time.Now().UTC()
	m.logs[l.PostID] = append(m.logs[l.PostID], *l)
	return nil
}

func (m *InMemoryStore) ListPublishLogsByPost(ctx context.Context, postID string) ([]domain.PublishLog, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	if _, err := m.GetPostByID(ctx, postID); err != nil {
		return nil, err
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	return append([]domain.PublishLog(nil), m.logs[postID]...), nil
}

func (m *InMemoryStore) CreateMediaAsset(ctx context.Context, asset *domain.MediaAsset) (*domain.MediaAsset, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}
	if asset.OrganizationID != "" && asset.OrganizationID != TenantFromContext(ctx).OrganizationID {
		err := errors.New("organization mismatch")
		return nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if asset.OrganizationID == "" {
		asset.OrganizationID = TenantFromContext(ctx).OrganizationID
	}
	if asset.ID != "" {
		if _, exists := m.media[asset.ID]; exists {
			return nil, errors.New("entity ID already exists")
		}
	}

	if asset.ID == "" {
		asset.ID = newUUID()
	}
	asset.CreatedAt = time.Now().UTC()
	cp := *asset
	m.media[cp.ID] = &cp
	return &cp, nil
}

func (m *InMemoryStore) GetSystemStats(ctx context.Context) (*domain.SystemStats, error) {
	if err := requireOrganization(ctx); err != nil {
		return nil, err
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	orgID := TenantFromContext(ctx).OrganizationID
	stats := &domain.SystemStats{}
	for _, c := range m.channels {
		if c.OrganizationID == orgID {
			stats.TotalChannels++
			if c.IsActive && c.TokenStatus == domain.TokenStatusActive {
				stats.ActiveChannels++
			}
		}
	}
	for _, post := range m.posts {
		if post.OrganizationID != orgID {
			continue
		}
		switch post.Status {
		case domain.PostStatusScheduled:
			stats.ScheduledPosts++
		case domain.PostStatusQueued, domain.PostStatusProcessing, domain.PostStatusAwaitingPlatform:
			stats.QueuedPosts++
		case domain.PostStatusPublished:
			stats.PublishedPosts++
		case domain.PostStatusFailed:
			if post.WaitingUntil() != nil {
				stats.ScheduledPosts++
			} else {
				stats.FailedPosts++
			}
		case domain.PostStatusPendingApproval:
			stats.PendingApprovalPosts++
		case domain.PostStatusRejected:
			stats.RejectedPosts++
		}
	}
	return stats, nil
}

func requireOrganization(ctx context.Context) error {
	if TenantFromContext(ctx).OrganizationID == "" {
		return errors.New("organization context required")
	}
	return nil
}
func affected(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("entity unavailable or state conflict")
	}
	return nil
}
func (s *PostgresStore) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }
func (m *InMemoryStore) Ping(ctx context.Context) error { return nil }
func (s *PostgresStore) ListOrganizationsForWorker(ctx context.Context) ([]domain.Organization, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id::text,name,slug FROM organizations ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Organization
	for rows.Next() {
		var o domain.Organization
		if err := rows.Scan(&o.ID, &o.Name, &o.Slug); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}
func (m *InMemoryStore) ListOrganizationsForWorker(ctx context.Context) ([]domain.Organization, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []domain.Organization
	for _, o := range m.organizations {
		out = append(out, *o)
	}
	return out, nil
}
func (s *PostgresStore) ClaimLegacyWorkspace(ctx context.Context, userID string) error {
	res, err := s.db.ExecContext(ctx, "UPDATE organization_members SET user_id=$1,updated_at=NOW() WHERE organization_id=$2 AND user_id=$3 AND org_role='OWNER'", userID, domain.DefaultOrganizationID, domain.DefaultUserID)
	return affected(res, err)
}
func (m *InMemoryStore) ClaimLegacyWorkspace(ctx context.Context, userID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.users[userID]; !ok {
		return errors.New("user not found")
	}
	for _, member := range m.members {
		if member.OrganizationID == domain.DefaultOrganizationID && member.UserID == domain.DefaultUserID && member.OrgRole == domain.OrgRoleOwner {
			member.UserID = userID
			return nil
		}
	}
	return errors.New("legacy workspace already claimed")
}

func (s *PostgresStore) RegisterAccount(ctx context.Context, user *domain.User, orgName string) (*domain.User, *domain.Organization, error) {
	return s.RegisterAccountWithIdentity(ctx, user, orgName, "", "")
}

// ErrIdentityTaken means the external account is already linked to a different user, or the user already has
// a different account linked for that provider.
var ErrIdentityTaken = errors.New("identity already linked to another account")

func (s *PostgresStore) LinkIdentity(ctx context.Context, userID, provider, providerUserID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var owner string
	err = tx.QueryRowContext(ctx, "SELECT user_id FROM user_identities WHERE provider=$1 AND provider_user_id=$2", provider, providerUserID).Scan(&owner)
	if err == nil {
		if owner == userID {
			return nil
		}
		return ErrIdentityTaken
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var existing int
	if err = tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM user_identities WHERE user_id=$1 AND provider=$2", userID, provider).Scan(&existing); err != nil {
		return err
	}
	if existing > 0 {
		return ErrIdentityTaken
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO user_identities(provider,provider_user_id,user_id) VALUES($1,$2,$3)", provider, providerUserID, userID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *PostgresStore) UnlinkIdentity(ctx context.Context, userID, provider string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM user_identities WHERE user_id=$1 AND provider=$2", userID, provider)
	return err
}

func (s *PostgresStore) UserHasIdentity(ctx context.Context, userID, provider string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM user_identities WHERE user_id=$1 AND provider=$2", userID, provider).Scan(&n)
	return n > 0, err
}

func (s *PostgresStore) GetUserByIdentity(ctx context.Context, provider, providerUserID string) (*domain.User, error) {
	var id string
	if err := s.db.QueryRowContext(ctx, "SELECT user_id FROM user_identities WHERE provider=$1 AND provider_user_id=$2", provider, providerUserID).Scan(&id); err != nil {
		return nil, err
	}
	return s.GetUserByID(ctx, id)
}

func (s *PostgresStore) RegisterAccountWithIdentity(ctx context.Context, user *domain.User, orgName, provider, providerUserID string) (*domain.User, *domain.Organization, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	now := time.Now().UTC()
	user.ID = newUUID()
	user.CreatedAt = now
	user.UpdatedAt = now
	org := &domain.Organization{ID: newUUID(), Name: orgName, CreatedAt: now, UpdatedAt: now}
	org.Slug = "workspace-" + org.ID
	if _, err = tx.ExecContext(ctx, "INSERT INTO users(id,email,password_hash,full_name,is_active,created_at,updated_at) VALUES($1,$2,$3,$4,$5,$6,$6)", user.ID, user.Email, user.PasswordHash, user.FullName, user.IsActive, now); err != nil {
		return nil, nil, err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO organizations(id,name,slug,created_at,updated_at) VALUES($1,$2,$3,$4,$4)", org.ID, org.Name, org.Slug, now); err != nil {
		return nil, nil, err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO organization_members(organization_id,user_id,org_role) VALUES($1,$2,'OWNER')", org.ID, user.ID); err != nil {
		return nil, nil, err
	}
	if provider != "" {
		if _, err = tx.ExecContext(ctx, "INSERT INTO user_identities(provider,provider_user_id,user_id) VALUES($1,$2,$3)", provider, providerUserID, user.ID); err != nil {
			return nil, nil, err
		}
	}
	if err = tx.Commit(); err != nil {
		return nil, nil, err
	}
	return user, org, nil
}
func (m *InMemoryStore) RegisterAccount(ctx context.Context, user *domain.User, orgName string) (*domain.User, *domain.Organization, error) {
	return m.RegisterAccountWithIdentity(ctx, user, orgName, "", "")
}

func (m *InMemoryStore) LinkIdentity(ctx context.Context, userID, provider, providerUserID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.users[userID]; !ok {
		return errors.New("user not found")
	}
	if owner, ok := m.identities[provider+"\x00"+providerUserID]; ok {
		if owner == userID {
			return nil
		}
		return ErrIdentityTaken
	}
	for key, owner := range m.identities {
		if owner == userID && strings.HasPrefix(key, provider+"\x00") {
			return ErrIdentityTaken
		}
	}
	m.identities[provider+"\x00"+providerUserID] = userID
	return nil
}

func (m *InMemoryStore) UnlinkIdentity(ctx context.Context, userID, provider string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for key, owner := range m.identities {
		if owner == userID && strings.HasPrefix(key, provider+"\x00") {
			delete(m.identities, key)
		}
	}
	return nil
}

func (m *InMemoryStore) UserHasIdentity(ctx context.Context, userID, provider string) (bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for key, owner := range m.identities {
		if owner == userID && strings.HasPrefix(key, provider+"\x00") {
			return true, nil
		}
	}
	return false, nil
}

func (m *InMemoryStore) GetUserByIdentity(ctx context.Context, provider, providerUserID string) (*domain.User, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	id, ok := m.identities[provider+"\x00"+providerUserID]
	if !ok {
		return nil, errors.New("identity not found")
	}
	cp := *m.users[id]
	return &cp, nil
}

func (m *InMemoryStore) RegisterAccountWithIdentity(ctx context.Context, user *domain.User, orgName, provider, providerUserID string) (*domain.User, *domain.Organization, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	email := strings.ToLower(user.Email)
	if _, exists := m.usersByEmail[email]; exists {
		return nil, nil, errors.New("email already registered")
	}
	if provider != "" {
		if _, exists := m.identities[provider+"\x00"+providerUserID]; exists {
			return nil, nil, errors.New("identity already linked")
		}
	}
	now := time.Now().UTC()
	user.ID = newUUID()
	user.CreatedAt = now
	user.UpdatedAt = now
	copyUser := *user
	org := &domain.Organization{ID: newUUID(), Name: orgName, CreatedAt: now, UpdatedAt: now}
	org.Slug = "workspace-" + org.ID
	copyOrg := *org
	member := &domain.OrganizationMember{ID: newUUID(), OrganizationID: org.ID, UserID: user.ID, OrgRole: domain.OrgRoleOwner, CreatedAt: now, UpdatedAt: now}
	m.users[user.ID] = &copyUser
	m.usersByEmail[email] = user.ID
	m.organizations[org.ID] = &copyOrg
	m.members[member.ID] = member
	if provider != "" {
		m.identities[provider+"\x00"+providerUserID] = user.ID
	}
	return user, org, nil
}
func (s *PostgresStore) CreateOAuthState(ctx context.Context, hash string, expires time.Time) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, "DELETE FROM oauth_states WHERE expires_at<NOW()"); err != nil {
		return err
	}

	_, err := s.db.ExecContext(ctx, "INSERT INTO oauth_states(state_hash,user_id,organization_id,expires_at) VALUES($1,$2,$3,$4)", hash, TenantFromContext(ctx).UserID, TenantFromContext(ctx).OrganizationID, expires)
	return err
}
func (s *PostgresStore) ConsumeOAuthState(ctx context.Context, hash string) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, "DELETE FROM oauth_states WHERE state_hash=$1 AND user_id=$2 AND organization_id=$3 AND expires_at>NOW()", hash, TenantFromContext(ctx).UserID, TenantFromContext(ctx).OrganizationID)
	return affected(res, err)
}
func (m *InMemoryStore) CreateOAuthState(ctx context.Context, hash string, expires time.Time) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.oauthStates == nil {
		m.oauthStates = make(map[string]oauthState)
	}
	for key, state := range m.oauthStates {
		if !state.Expires.After(time.Now()) {
			delete(m.oauthStates, key)
		}
	}

	m.oauthStates[hash] = oauthState{OrgID: TenantFromContext(ctx).OrganizationID, UserID: TenantFromContext(ctx).UserID, Expires: expires}
	return nil
}
func (m *InMemoryStore) ConsumeOAuthState(ctx context.Context, hash string) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	state, exists := m.oauthStates[hash]
	if !exists || state.OrgID != TenantFromContext(ctx).OrganizationID || state.UserID != TenantFromContext(ctx).UserID || !state.Expires.After(time.Now()) {
		return errors.New("OAuth state invalid or already consumed")
	}
	delete(m.oauthStates, hash)
	return nil
}

func (m *InMemoryStore) isOnlyOwnerLocked(orgID, userID string) bool {
	target, others := false, false
	for _, mem := range m.members {
		if mem.OrganizationID != orgID || mem.OrgRole != domain.OrgRoleOwner {
			continue
		}
		if mem.UserID == userID {
			target = true
		} else {
			others = true
		}
	}
	return target && !others
}
