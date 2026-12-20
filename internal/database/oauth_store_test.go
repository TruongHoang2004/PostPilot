package database

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// exerciseOAuthStore checks the OAuth connector contract shared by both stores.
func exerciseOAuthStore(t *testing.T, store Store, cleanup func(userID, orgID, clientID string)) {
	t.Helper()
	ctx := t.Context()
	user, org, err := store.RegisterAccount(ctx, &domain.User{Email: newUUID() + "@oauth.test", FullName: "O", PasswordHash: "h", IsActive: true}, "OAuth WS")
	if err != nil {
		t.Fatal(err)
	}
	clientID := "ppc_" + newUUID()
	if cleanup != nil {
		t.Cleanup(func() { cleanup(user.ID, org.ID, clientID) })
	}

	code := &domain.OAuthCode{Hash: "code-" + newUUID(), ClientID: clientID, UserID: user.ID, OrganizationID: org.ID,
		RedirectURI: "https://claude.ai/api/mcp/auth_callback", CodeChallenge: "chal", Resource: "https://x/mcp", ExpiresAt: time.Now().Add(time.Minute)}
	if err := store.CreateOAuthCode(ctx, code); err != nil {
		t.Fatal(err)
	}
	got, err := store.ConsumeOAuthCode(ctx, code.Hash)
	if err != nil || got.UserID != user.ID || got.OrganizationID != org.ID || got.CodeChallenge != "chal" || got.Resource != "https://x/mcp" || got.ClientID != clientID {
		t.Fatalf("consume code: %+v %v", got, err)
	}
	if _, err := store.ConsumeOAuthCode(ctx, code.Hash); !errors.Is(err, ErrOAuthNotFound) {
		t.Fatalf("code reused: %v", err)
	}
	expired := *code
	expired.Hash, expired.ExpiresAt = "code-"+newUUID(), time.Now().Add(-time.Second)
	if err := store.CreateOAuthCode(ctx, &expired); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ConsumeOAuthCode(ctx, expired.Hash); !errors.Is(err, ErrOAuthNotFound) {
		t.Fatalf("expired code accepted: %v", err)
	}

	tok := func(kind string, ttl time.Duration) *domain.OAuthToken {
		tk := &domain.OAuthToken{Hash: kind + "-" + newUUID(), Kind: kind, ClientID: clientID, UserID: user.ID, OrganizationID: org.ID, Resource: "https://x/mcp", ExpiresAt: time.Now().Add(ttl)}
		if err := store.CreateOAuthToken(ctx, tk); err != nil {
			t.Fatal(err)
		}
		return tk
	}
	access, refresh := tok(domain.OAuthTokenAccess, time.Hour), tok(domain.OAuthTokenRefresh, time.Hour)
	if a, err := store.GetOAuthAccessToken(ctx, access.Hash); err != nil || a.UserID != user.ID || a.OrganizationID != org.ID || a.Resource != "https://x/mcp" {
		t.Fatalf("get access: %+v %v", a, err)
	}
	if _, err := store.GetOAuthAccessToken(ctx, refresh.Hash); !errors.Is(err, ErrOAuthNotFound) {
		t.Fatal("a refresh token must not work as an access token")
	}
	if _, err := store.ConsumeOAuthRefreshToken(ctx, access.Hash); !errors.Is(err, ErrOAuthNotFound) {
		t.Fatal("an access token must not work as a refresh token")
	}
	if r, err := store.ConsumeOAuthRefreshToken(ctx, refresh.Hash); err != nil || r.ClientID != clientID {
		t.Fatalf("consume refresh: %+v %v", r, err)
	}
	if _, err := store.ConsumeOAuthRefreshToken(ctx, refresh.Hash); !errors.Is(err, ErrOAuthNotFound) {
		t.Fatal("refresh token reused")
	}
	old := tok(domain.OAuthTokenAccess, -time.Second)
	if _, err := store.GetOAuthAccessToken(ctx, old.Hash); !errors.Is(err, ErrOAuthNotFound) {
		t.Fatal("expired access token accepted")
	}

	live, liveRefresh := tok(domain.OAuthTokenAccess, time.Hour), tok(domain.OAuthTokenRefresh, time.Hour)
	if n, err := store.DeleteOAuthTokensForUser(ctx, user.ID); err != nil || n < 2 {
		t.Fatalf("revoke: n=%d err=%v", n, err)
	}
	if _, err := store.GetOAuthAccessToken(ctx, live.Hash); !errors.Is(err, ErrOAuthNotFound) {
		t.Fatal("revoked access token still works")
	}
	if _, err := store.ConsumeOAuthRefreshToken(ctx, liveRefresh.Hash); !errors.Is(err, ErrOAuthNotFound) {
		t.Fatal("revoked refresh token still works")
	}
}

func TestInMemoryOAuthStore(t *testing.T) {
	exerciseOAuthStore(t, NewInMemoryStore(), nil)
}

// Run only against an explicitly designated disposable database.
func TestPostgresOAuthStore(t *testing.T) {
	dsn := os.Getenv("POSTPILOT_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("disposable PostgreSQL not configured; set POSTPILOT_TEST_DATABASE_URL")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := NewMigrator(db, slog.New(slog.NewTextHandler(io.Discard, nil))).Up(t.Context()); err != nil {
		t.Fatal(err)
	}
	exerciseOAuthStore(t, NewPostgresStore(db), func(userID, orgID, clientID string) {
		db.ExecContext(context.Background(), "DELETE FROM users WHERE id=$1", userID)
		db.ExecContext(context.Background(), "DELETE FROM organizations WHERE id=$1", orgID)
	})
}
