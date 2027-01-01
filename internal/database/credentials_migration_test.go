package database_test

import (
	"testing"

	"github.com/TruongHoang2004/PostPilot/internal/database"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// Migration 000015 only adds columns: a channel that existed before it keeps every value, down and up again.
func TestPostgresRefreshCredentialMigrationKeepsChannels(t *testing.T) {
	onPostgres(t, func(t *testing.T, e *credEnv) {
		files, err := database.LoadEmbeddedMigrations()
		if err != nil {
			t.Fatal(err)
		}
		var up, down string
		for _, f := range files {
			if f.Version == "000015" {
				up, down = f.UpSQL, f.DownSQL
			}
		}
		if up == "" || down == "" {
			t.Fatal("migration 000015 not found")
		}
		exec := func(query string, args ...any) {
			t.Helper()
			if _, err := e.postgres.ExecContext(t.Context(), query, args...); err != nil {
				t.Fatal(err)
			}
		}
		ch, err := e.store.UpsertChannel(e.ctx, &domain.Channel{Platform: domain.PlatformFacebook, ExternalID: unique("page"), Name: "Trang của tôi", EncryptedAccessToken: "cipher", TokenStatus: "WARNING", IsActive: true})
		if err != nil {
			t.Fatal(err)
		}
		exec(down) // the schema of 000014
		t.Cleanup(func() { _, _ = e.postgres.Exec(up) })
		exec("UPDATE channels SET token_expires_at='2026-05-05T05:05:05.123456Z', last_checked_at='2026-06-06T06:06:06Z', rate_limit_call_count=7 WHERE id=$1", ch.ID)

		row := func(expression string) (got string) {
			t.Helper()
			if err := e.postgres.QueryRowContext(t.Context(), "SELECT "+expression+" FROM channels c WHERE id=$1", ch.ID).Scan(&got); err != nil {
				t.Fatal(err)
			}
			return got
		}
		const others = "(to_jsonb(c) - 'encrypted_refresh_token' - 'refresh_token_expires_at')::text"
		const added = "concat('[', c.encrypted_refresh_token, '] ', coalesce(c.refresh_token_expires_at::text, 'NULL'))"
		before := row("to_jsonb(c)::text")
		for step := range 2 {
			exec(up)
			if got := row(others); got != before {
				t.Fatalf("round %d changed the channel\n got %s\nwant %s", step, got, before)
			}
			if got := row(added); got != "[] NULL" {
				t.Fatalf("round %d: new columns are %s", step, got)
			}
			exec(down)
			if got := row("to_jsonb(c)::text"); got != before {
				t.Fatalf("round %d: down changed the channel\n got %s\nwant %s", step, got, before)
			}
		}
		exec(up)
	})
}
