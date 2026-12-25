package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// CredentialFunc looks at a credential read under its lock and says what to store. It must not use the store: it runs
// while a transaction, and its connection, is open.
type CredentialFunc = func(domain.ChannelCredential) (domain.CredentialChange, error)

const (
	// credentialWork bounds fn plus the write. Callers limit the provider call inside fn to well below it.
	credentialWork = 15 * time.Second
	// credentialRewrite bounds the second write after the first one failed.
	credentialRewrite = 5 * time.Second
)

var errCredentialLockTimeout = errors.New("credential lock timeout")

// RefreshChannelCredential runs fn while holding the cross-process credential lock of one channel of the caller's
// organization, and returns the credential as stored afterwards.
//
// A replace or disconnect is written only if the stored refresh token is still the one fn was given: a reconnect does
// not take this lock, and it always wins. The work is detached from the caller's cancellation, because a platform may
// have invalidated the old refresh token by the time the caller goes away; fn decides itself whether to start. If the
// write fails it is tried once more, without the lock but with the same comparison.
func (s *PostgresStore) RefreshChannelCredential(ctx context.Context, channelID string, lockTimeout time.Duration, fn CredentialFunc) (domain.ChannelCredential, error) {
	if err := requireOrganization(ctx); err != nil {
		return domain.ChannelCredential{}, err
	}
	orgID := TenantFromContext(ctx).OrganizationID
	detached := context.WithoutCancel(ctx)
	work, cancel := context.WithTimeout(detached, lockTimeout+credentialWork)
	defer cancel()

	stored, change, err := s.changeCredentialLocked(work, orgID, channelID, lockTimeout, fn)
	var failed *credentialWriteError
	if !errors.As(err, &failed) {
		return stored, err
	}
	again, cancelAgain := context.WithTimeout(detached, credentialRewrite)
	defer cancelAgain()
	tx, err := s.db.BeginTx(again, nil)
	if err != nil {
		return domain.ChannelCredential{}, err
	}
	defer tx.Rollback()
	// The driver cannot interrupt a statement, so the server has to end a wait for the row.
	if err := setLockTimeout(again, tx, min(lockTimeout, credentialRewrite)); err != nil {
		return domain.ChannelCredential{}, err
	}
	row, err := writeCredential(again, tx, stored, change)
	if err != nil {
		return domain.ChannelCredential{}, err
	}
	return row, tx.Commit()
}

// credentialWriteError marks a failure after fn decided on a change.
type credentialWriteError struct{ err error }

func (e *credentialWriteError) Error() string { return "store credential: " + e.err.Error() }

func (s *PostgresStore) changeCredentialLocked(ctx context.Context, orgID, channelID string, lockTimeout time.Duration, fn CredentialFunc) (stored domain.ChannelCredential, change domain.CredentialChange, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return stored, change, err
	}
	defer tx.Rollback()
	if stored, err = lockCredential(ctx, tx, orgID, channelID, lockTimeout); err != nil {
		return stored, change, err
	}
	if change, err = fn(stored); err != nil || change.Action == domain.CredentialKeep {
		return stored, change, err
	}
	row, err := writeCredential(ctx, tx, stored, change)
	if errors.Is(err, domain.ErrChannelNotFound) {
		return stored, change, err
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		return stored, change, &credentialWriteError{err}
	}
	return row, change, nil
}

// lockCredential takes the credential lock of a channel until the end of the transaction, and reads the credential.
func lockCredential(ctx context.Context, tx *sql.Tx, orgID, channelID string, lockTimeout time.Duration) (domain.ChannelCredential, error) {
	// The second read below must see what the previous lock holder committed.
	if _, err := tx.ExecContext(ctx, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED"); err != nil {
		return domain.ChannelCredential{}, err
	}
	// Before the lock, so another organization's channel id cannot hold or wait on it.
	if stored, err := readCredential(ctx, tx, orgID, channelID); err != nil {
		return stored, err
	}
	if err := setLockTimeout(ctx, tx, lockTimeout); err != nil {
		return domain.ChannelCredential{}, err
	}
	// Advisory, not FOR UPDATE: rate-limit and status writes to the row must not wait for a provider.
	if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", "channel-credential|"+orgID+"|"+channelID); err != nil {
		return domain.ChannelCredential{}, err
	}
	return readCredential(ctx, tx, orgID, channelID)
}

// RemoveChannel deletes a channel with its posts, and its connection if nothing else uses it. It returns the last
// credential, so that the access can be revoked, and how many of the posts were being published or waited for the
// platform: with such posts it does nothing but answer domain.ErrChannelBusy, unless abandon is set. A refresh that is
// running ends first, because it may replace the token.
func (s *PostgresStore) RemoveChannel(ctx context.Context, id string, abandon bool, lockTimeout time.Duration) (removed domain.ChannelCredential, open int, err error) {
	if err := requireOrganization(ctx); err != nil {
		return removed, 0, err
	}
	orgID := TenantFromContext(ctx).OrganizationID
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return removed, 0, err
	}
	defer tx.Rollback()
	if _, err := lockCredential(ctx, tx, orgID, id, lockTimeout); err != nil {
		return removed, 0, err
	}
	if err := setLockTimeout(ctx, tx, postLockTimeout); err != nil {
		return removed, 0, err
	}
	// The deletion takes the channel off its library items, and everybody else locks an item before its posts.
	if _, err := tx.ExecContext(ctx, `SELECT id FROM library_items WHERE channel_id = $1 AND organization_id = $2 ORDER BY id FOR NO KEY UPDATE`, id, orgID); err != nil {
		return removed, 0, err
	}
	// The row keeps new posts away, the rows of the posts keep a run from starting.
	var connection string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(connection_id::text, '') FROM channels WHERE id = $1 AND organization_id = $2 FOR UPDATE`, id, orgID).Scan(&connection); errors.Is(err, sql.ErrNoRows) {
		return removed, 0, domain.ErrChannelNotFound
	} else if err != nil {
		return removed, 0, err
	}
	// FILTER and not WHERE: PostgreSQL would move a WHERE inside, and lock only the posts that are on their way already.
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FILTER (WHERE status IN ('PROCESSING', 'AWAITING_PLATFORM')) FROM (
			SELECT status FROM posts WHERE channel_id = $1 AND organization_id = $2 ORDER BY id FOR UPDATE
		) p`, id, orgID).Scan(&open); err != nil {
		return removed, 0, err
	}
	if open > 0 && !abandon {
		return removed, open, domain.ErrChannelBusy
	}
	removed, err = scanCredential(tx.QueryRowContext(ctx, `DELETE FROM channels WHERE id = $1 AND organization_id = $2
		RETURNING `+credentialColumns+`, `+utcText("token_expires_at")+`, `+utcText("refresh_token_expires_at"), id, orgID))
	if err != nil {
		return removed, open, err
	}
	if connection != "" {
		// Its lock first: a channel that is being connected with it at the same time is seen by the second statement.
		for _, query := range []string{`SELECT id FROM channel_connections WHERE id = $1 AND organization_id = $2 FOR UPDATE`,
			`DELETE FROM channel_connections c WHERE id = $1 AND organization_id = $2 AND NOT EXISTS (SELECT 1 FROM channels WHERE connection_id = c.id)`} {
			if _, err := tx.ExecContext(ctx, query, connection, orgID); err != nil {
				return removed, open, err
			}
		}
	}
	if err := tx.Commit(); err != nil && !s.removedAfterAll(ctx, orgID, id) {
		return removed, open, err
	}
	return removed, open, nil
}

// removedAfterAll reports whether a channel is gone although its removal ended with an error: when only the answer to the
// commit was lost, nobody else would take the access back. The lock waits for a removal that is still running.
func (s *PostgresStore) removedAfterAll(ctx context.Context, orgID, id string) bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*postLockTimeout)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false
	}
	defer tx.Rollback()
	_, err = lockCredential(ctx, tx, orgID, id, postLockTimeout)
	return errors.Is(err, domain.ErrChannelNotFound)
}

// RenameChannel stores the name the platform shows for the account now, also for its connection when that is the account
// itself. The connection goes first: a channel that keeps its old name is renamed again after the next check.
func (s *PostgresStore) RenameChannel(ctx context.Context, id, name string) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	orgID := TenantFromContext(ctx).OrganizationID
	if _, err := s.db.ExecContext(ctx, `UPDATE channel_connections a SET account_name = $1, updated_at = NOW() FROM channels c
		WHERE c.id = $2 AND c.organization_id = $3 AND a.id = c.connection_id AND a.organization_id = $3 AND a.account_id = c.external_id`, name, id, orgID); err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, "UPDATE channels SET name = $1, updated_at = NOW() WHERE id = $2 AND organization_id = $3", name, id, orgID)
	return affected(res, err)
}

func setLockTimeout(ctx context.Context, tx *sql.Tx, d time.Duration) error {
	_, err := tx.ExecContext(ctx, fmt.Sprintf("SET LOCAL lock_timeout = %d", max(1, d.Milliseconds())))
	return err
}

const credentialColumns = `id::text, organization_id::text, platform, external_id, token_status, encrypted_access_token, encrypted_refresh_token`

func scanCredential(row *sql.Row) (domain.ChannelCredential, error) {
	var c domain.ChannelCredential
	var platform, expires, refreshExpires string
	err := row.Scan(&c.ChannelID, &c.OrganizationID, &platform, &c.ExternalID, &c.TokenStatus, &c.EncryptedAccessToken, &c.EncryptedRefreshToken, &expires, &refreshExpires)
	if errors.Is(err, sql.ErrNoRows) {
		return c, domain.ErrChannelNotFound
	}
	if err != nil {
		return c, err
	}
	c.Platform = domain.NormalizePlatform(domain.PlatformType(platform))
	err = scanUTC(expires, &c.AccessExpiresAt, refreshExpires, &c.RefreshExpiresAt)
	return c, err
}

func readCredential(ctx context.Context, tx *sql.Tx, orgID, channelID string) (domain.ChannelCredential, error) {
	return scanCredential(tx.QueryRowContext(ctx, `SELECT `+credentialColumns+`, `+utcText("token_expires_at")+`, `+utcText("refresh_token_expires_at")+`
		FROM channels WHERE id = $1 AND organization_id = $2`, channelID, orgID))
}

// writeCredential applies change if the refresh token is still the one in stored, and returns the row as it is now.
func writeCredential(ctx context.Context, tx *sql.Tx, stored domain.ChannelCredential, change domain.CredentialChange) (domain.ChannelCredential, error) {
	var query string
	args := []any{stored.ChannelID, stored.OrganizationID, stored.EncryptedRefreshToken}
	switch change.Action {
	case domain.CredentialReplace:
		n := change.Credential
		query = `UPDATE channels SET token_status = $4, encrypted_access_token = $5, token_expires_at = $6,
			encrypted_refresh_token = $7, refresh_token_expires_at = $8, updated_at = NOW()`
		args = append(args, domain.TokenStatusActive, n.EncryptedAccessToken, storedTime(n.AccessExpiresAt), n.EncryptedRefreshToken, storedTime(n.RefreshExpiresAt))
	case domain.CredentialDisconnect:
		query = `UPDATE channels SET token_status = $4, updated_at = NOW()`
		args = append(args, domain.TokenStatusExpired)
	default:
		return stored, fmt.Errorf("unknown credential action %d", change.Action)
	}
	row, err := scanCredential(tx.QueryRowContext(ctx, query+`
		WHERE id = $1 AND organization_id = $2 AND encrypted_refresh_token = $3
		RETURNING `+credentialColumns+`, `+utcText("token_expires_at")+`, `+utcText("refresh_token_expires_at"), args...))
	if errors.Is(err, domain.ErrChannelNotFound) {
		return readCredential(ctx, tx, stored.OrganizationID, stored.ChannelID) // reconnected meanwhile: that one counts
	}
	return row, err
}

// MarkChannelTokenChecked records a successful check without touching the status, so it cannot undo a disconnect made
// by another process.
func (s *PostgresStore) MarkChannelTokenChecked(ctx context.Context, id string, checkedAt time.Time) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, "UPDATE channels SET last_checked_at = $1, updated_at = NOW() WHERE id = $2 AND organization_id = $3",
		checkedAt, id, TenantFromContext(ctx).OrganizationID)
	return affected(res, err)
}

// storedTime is a time as both stores keep it: UTC with PostgreSQL's microsecond precision.
func storedTime(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC().Truncate(time.Microsecond)
	return &u
}

const utcLayout = "2006-01-02T15:04:05.000000Z"

// utcText selects a nullable timestamp as text that does not depend on the session's time zone or date style.
func utcText(column string) string {
	return `COALESCE(to_char(` + column + ` AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'), '')`
}

// scanUTC parses the utcText of an access and a refresh expiry. A value it cannot read is an error, not "now".
func scanUTC(access string, accessAt **time.Time, refresh string, refreshAt **time.Time) error {
	for _, v := range []struct {
		raw string
		dst **time.Time
	}{{access, accessAt}, {refresh, refreshAt}} {
		*v.dst = nil
		if v.raw == "" {
			continue
		}
		t, err := time.Parse(utcLayout, v.raw)
		if err != nil {
			return fmt.Errorf("read token expiry: %w", err)
		}
		*v.dst = &t
	}
	return nil
}

// ----------------------------------------------------------------------------------------------------------------
// In-memory store
// ----------------------------------------------------------------------------------------------------------------

func (m *InMemoryStore) credentialLock(channelID string) chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.credentialLocks == nil {
		m.credentialLocks = map[string]chan struct{}{}
	}
	lock := m.credentialLocks[channelID]
	if lock == nil {
		lock = make(chan struct{}, 1)
		m.credentialLocks[channelID] = lock
	}
	return lock
}

func (m *InMemoryStore) credential(orgID, channelID string) (domain.ChannelCredential, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	c, ok := m.channels[channelID]
	if !ok || c.OrganizationID != orgID {
		return domain.ChannelCredential{}, domain.ErrChannelNotFound
	}
	return memoryCredential(c), nil
}

func memoryCredential(c *domain.Channel) domain.ChannelCredential {
	return domain.ChannelCredential{ChannelID: c.ID, OrganizationID: c.OrganizationID, Platform: c.Platform, ExternalID: c.ExternalID, TokenStatus: c.TokenStatus,
		EncryptedAccessToken: c.EncryptedAccessToken, AccessExpiresAt: storedTime(c.TokenExpiresAt),
		EncryptedRefreshToken: c.EncryptedRefreshToken, RefreshExpiresAt: storedTime(c.RefreshTokenExpiresAt)}
}

// lockedCredential takes the credential lock of a channel until unlock is called, and reads the credential.
func (m *InMemoryStore) lockedCredential(ctx context.Context, orgID, channelID string, lockTimeout time.Duration) (stored domain.ChannelCredential, unlock func(), err error) {
	if _, err := m.credential(orgID, channelID); err != nil {
		return stored, nil, err
	}
	lock := m.credentialLock(channelID)
	timeout := time.NewTimer(lockTimeout)
	defer timeout.Stop()
	select {
	case lock <- struct{}{}:
	case <-ctx.Done():
		return stored, nil, ctx.Err()
	case <-timeout.C:
		return stored, nil, errCredentialLockTimeout
	}
	if stored, err = m.credential(orgID, channelID); err != nil {
		<-lock
		return stored, nil, err
	}
	return stored, func() { <-lock }, nil
}

func (m *InMemoryStore) RemoveChannel(ctx context.Context, id string, abandon bool, lockTimeout time.Duration) (removed domain.ChannelCredential, open int, err error) {
	if err := requireOrganization(ctx); err != nil {
		return removed, 0, err
	}
	orgID := TenantFromContext(ctx).OrganizationID
	_, unlock, err := m.lockedCredential(ctx, orgID, id, lockTimeout)
	if err != nil {
		return removed, 0, err
	}
	defer unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.channels[id]
	if !ok || c.OrganizationID != orgID {
		return removed, 0, domain.ErrChannelNotFound
	}
	for _, p := range m.posts {
		if p.ChannelID == id && (p.Status == domain.PostStatusProcessing || p.Status == domain.PostStatusAwaitingPlatform) {
			open++
		}
	}
	if open > 0 && !abandon {
		return removed, open, domain.ErrChannelBusy
	}
	removed = memoryCredential(c)
	m.deleteChannel(c)
	if !slices.ContainsFunc(slices.Collect(maps.Values(m.channels)), func(other *domain.Channel) bool { return other.ConnectionID == c.ConnectionID }) {
		delete(m.connections, c.ConnectionID)
	}
	return removed, open, nil
}

func (m *InMemoryStore) RenameChannel(ctx context.Context, id, name string) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.channels[id]
	if !ok || c.OrganizationID != TenantFromContext(ctx).OrganizationID {
		return domain.ErrChannelNotFound
	}
	c.Name, c.UpdatedAt = name, time.Now().UTC()
	if a := m.connections[c.ConnectionID]; a != nil && a.AccountID == c.ExternalID {
		a.AccountName, a.UpdatedAt = name, c.UpdatedAt
	}
	return nil
}

func (m *InMemoryStore) RefreshChannelCredential(ctx context.Context, channelID string, lockTimeout time.Duration, fn CredentialFunc) (domain.ChannelCredential, error) {
	if err := requireOrganization(ctx); err != nil {
		return domain.ChannelCredential{}, err
	}
	orgID := TenantFromContext(ctx).OrganizationID
	stored, unlock, err := m.lockedCredential(ctx, orgID, channelID, lockTimeout)
	if err != nil {
		return stored, err
	}
	defer unlock()
	change, err := fn(stored)
	if err != nil || change.Action == domain.CredentialKeep {
		return stored, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.channels[channelID]
	if !ok || c.OrganizationID != orgID {
		return domain.ChannelCredential{}, domain.ErrChannelNotFound
	}
	if c.EncryptedRefreshToken != stored.EncryptedRefreshToken {
		return memoryCredential(c), nil
	}
	switch change.Action {
	case domain.CredentialReplace:
		n := change.Credential
		c.TokenStatus, c.EncryptedAccessToken, c.TokenExpiresAt = domain.TokenStatusActive, n.EncryptedAccessToken, storedTime(n.AccessExpiresAt)
		c.EncryptedRefreshToken, c.RefreshTokenExpiresAt = n.EncryptedRefreshToken, storedTime(n.RefreshExpiresAt)
	case domain.CredentialDisconnect:
		c.TokenStatus = domain.TokenStatusExpired
	default:
		return stored, fmt.Errorf("unknown credential action %d", change.Action)
	}
	c.UpdatedAt = time.Now().UTC()
	return memoryCredential(c), nil
}

func (m *InMemoryStore) MarkChannelTokenChecked(ctx context.Context, id string, checkedAt time.Time) error {
	if err := requireOrganization(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.channels[id]
	if !ok || c.OrganizationID != TenantFromContext(ctx).OrganizationID {
		return domain.ErrChannelNotFound
	}
	c.LastCheckedAt, c.UpdatedAt = &checkedAt, time.Now().UTC()
	return nil
}
