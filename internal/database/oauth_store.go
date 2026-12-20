package database

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// OAuth connector storage. These lookups run before any tenant exists (the caller is an OAuth
// client, not a signed-in user), so they take user and organization ids explicitly instead of
// reading them from the tenant context. Codes and tokens are only ever stored and queried by hash.

// ErrOAuthNotFound means the code or token does not exist, is expired or was already used.
var ErrOAuthNotFound = errors.New("oauth grant not found, expired or already used")

func (s *PostgresStore) CreateOAuthCode(ctx context.Context, c *domain.OAuthCode) error {
	if _, err := s.db.ExecContext(ctx, "DELETE FROM oauth_codes WHERE expires_at<NOW()"); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx,
		"INSERT INTO oauth_codes(code_hash,client_id,user_id,organization_id,redirect_uri,code_challenge,resource,expires_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8)",
		c.Hash, c.ClientID, c.UserID, c.OrganizationID, c.RedirectURI, c.CodeChallenge, c.Resource, c.ExpiresAt)
	return err
}

func (s *PostgresStore) ConsumeOAuthCode(ctx context.Context, hash string) (*domain.OAuthCode, error) {
	var c domain.OAuthCode
	err := s.db.QueryRowContext(ctx,
		"DELETE FROM oauth_codes WHERE code_hash=$1 AND expires_at>NOW() RETURNING code_hash, client_id, user_id::text, organization_id::text, redirect_uri, code_challenge, resource",
		hash).Scan(&c.Hash, &c.ClientID, &c.UserID, &c.OrganizationID, &c.RedirectURI, &c.CodeChallenge, &c.Resource)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrOAuthNotFound
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

func (s *PostgresStore) CreateOAuthToken(ctx context.Context, t *domain.OAuthToken) error {
	if _, err := s.db.ExecContext(ctx, "DELETE FROM oauth_tokens WHERE expires_at<NOW()"); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx,
		"INSERT INTO oauth_tokens(token_hash,kind,client_id,user_id,organization_id,resource,expires_at) VALUES($1,$2,$3,$4,$5,$6,$7)",
		t.Hash, t.Kind, t.ClientID, t.UserID, t.OrganizationID, t.Resource, t.ExpiresAt)
	return err
}

func (s *PostgresStore) GetOAuthAccessToken(ctx context.Context, hash string) (*domain.OAuthToken, error) {
	t := domain.OAuthToken{Kind: domain.OAuthTokenAccess}
	err := s.db.QueryRowContext(ctx,
		"SELECT token_hash, client_id, user_id::text, organization_id::text, resource FROM oauth_tokens WHERE token_hash=$1 AND kind='access' AND expires_at>NOW()",
		hash).Scan(&t.Hash, &t.ClientID, &t.UserID, &t.OrganizationID, &t.Resource)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrOAuthNotFound
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func (s *PostgresStore) ConsumeOAuthRefreshToken(ctx context.Context, hash string) (*domain.OAuthToken, error) {
	t := domain.OAuthToken{Kind: domain.OAuthTokenRefresh}
	err := s.db.QueryRowContext(ctx,
		"DELETE FROM oauth_tokens WHERE token_hash=$1 AND kind='refresh' AND expires_at>NOW() RETURNING token_hash, client_id, user_id::text, organization_id::text, resource",
		hash).Scan(&t.Hash, &t.ClientID, &t.UserID, &t.OrganizationID, &t.Resource)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrOAuthNotFound
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func (s *PostgresStore) DeleteOAuthTokensForUser(ctx context.Context, userID string) (int, error) {
	res, err := s.db.ExecContext(ctx, "DELETE FROM oauth_tokens WHERE user_id=$1", userID)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// memOAuth holds the in-memory OAuth tables. It has its own lock so OAuth calls never hold the
// main store lock.
type memOAuth struct {
	mu     sync.Mutex
	codes  map[string]domain.OAuthCode
	tokens map[string]domain.OAuthToken
}

func (m *InMemoryStore) oauthTables() *memOAuth {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.oauth == nil {
		m.oauth = &memOAuth{codes: map[string]domain.OAuthCode{}, tokens: map[string]domain.OAuthToken{}}
	}
	return m.oauth
}

func (m *InMemoryStore) CreateOAuthCode(ctx context.Context, c *domain.OAuthCode) error {
	o := m.oauthTables()
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now()
	for k, v := range o.codes {
		if !v.ExpiresAt.After(now) {
			delete(o.codes, k)
		}
	}
	o.codes[c.Hash] = *c
	return nil
}

func (m *InMemoryStore) ConsumeOAuthCode(ctx context.Context, hash string) (*domain.OAuthCode, error) {
	o := m.oauthTables()
	o.mu.Lock()
	defer o.mu.Unlock()
	c, ok := o.codes[hash]
	if !ok {
		return nil, ErrOAuthNotFound
	}
	delete(o.codes, hash)
	if !c.ExpiresAt.After(time.Now()) {
		return nil, ErrOAuthNotFound
	}
	return &c, nil
}

func (m *InMemoryStore) CreateOAuthToken(ctx context.Context, t *domain.OAuthToken) error {
	o := m.oauthTables()
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now()
	for k, v := range o.tokens {
		if !v.ExpiresAt.After(now) {
			delete(o.tokens, k)
		}
	}
	o.tokens[t.Hash] = *t
	return nil
}

func (m *InMemoryStore) GetOAuthAccessToken(ctx context.Context, hash string) (*domain.OAuthToken, error) {
	o := m.oauthTables()
	o.mu.Lock()
	defer o.mu.Unlock()
	t, ok := o.tokens[hash]
	if !ok || t.Kind != domain.OAuthTokenAccess || !t.ExpiresAt.After(time.Now()) {
		return nil, ErrOAuthNotFound
	}
	return &t, nil
}

func (m *InMemoryStore) ConsumeOAuthRefreshToken(ctx context.Context, hash string) (*domain.OAuthToken, error) {
	o := m.oauthTables()
	o.mu.Lock()
	defer o.mu.Unlock()
	t, ok := o.tokens[hash]
	if !ok || t.Kind != domain.OAuthTokenRefresh {
		return nil, ErrOAuthNotFound
	}
	delete(o.tokens, hash)
	if !t.ExpiresAt.After(time.Now()) {
		return nil, ErrOAuthNotFound
	}
	return &t, nil
}

func (m *InMemoryStore) DeleteOAuthTokensForUser(ctx context.Context, userID string) (int, error) {
	o := m.oauthTables()
	o.mu.Lock()
	defer o.mu.Unlock()
	n := 0
	for k, t := range o.tokens {
		if t.UserID == userID {
			delete(o.tokens, k)
			n++
		}
	}
	return n, nil
}
