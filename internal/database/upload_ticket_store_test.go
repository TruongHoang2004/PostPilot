package database

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// exerciseUploadTicketStore checks the upload ticket contract shared by both stores.
func exerciseUploadTicketStore(t *testing.T, store Store, cleanup func(userID, orgID string)) {
	t.Helper()
	ctx := t.Context()
	user, org, err := store.RegisterAccount(ctx, &domain.User{Email: newUUID() + "@ticket.test", FullName: "T", PasswordHash: "h", IsActive: true}, "Ticket WS")
	if err != nil {
		t.Fatal(err)
	}
	if cleanup != nil {
		t.Cleanup(func() { cleanup(user.ID, org.ID) })
	}
	create := func(ttl time.Duration) string {
		t.Helper()
		tk := &domain.UploadTicket{Hash: "ticket-" + newUUID(), UserID: user.ID, OrganizationID: org.ID, FileName: "vấn tuệ.mp4", MimeType: "video/mp4", FileSizeBytes: 54_000_000, ExpiresAt: time.Now().Add(ttl)}
		if err := store.CreateUploadTicket(ctx, tk); err != nil {
			t.Fatal(err)
		}
		return tk.Hash
	}

	hash := create(time.Minute)
	var won, used atomic.Int32
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			got, err := store.ConsumeUploadTicket(ctx, hash)
			switch {
			case errors.Is(err, ErrUploadTicketUsed):
				used.Add(1)
			case err != nil:
				t.Errorf("consume: %v", err)
			case got.UserID != user.ID || got.OrganizationID != org.ID || got.FileName != "vấn tuệ.mp4" || got.MimeType != "video/mp4" || got.FileSizeBytes != 54_000_000:
				t.Errorf("consume: %+v", got)
			default:
				won.Add(1)
			}
		})
	}
	wg.Wait()
	if won.Load() != 1 || used.Load() != 9 {
		t.Fatalf("consumed %d times, refused %d", won.Load(), used.Load())
	}
	if _, err := store.ConsumeUploadTicket(ctx, create(-time.Second)); !errors.Is(err, ErrUploadTicketExpired) {
		t.Fatalf("expired: %v", err)
	}
	if _, err := store.ConsumeUploadTicket(ctx, "missing"); !errors.Is(err, ErrUploadTicketInvalid) {
		t.Fatalf("missing: %v", err)
	}
	old := create(-uploadTicketRetention - time.Minute)
	create(time.Minute) // cleans up tickets past retention
	if _, err := store.ConsumeUploadTicket(ctx, old); !errors.Is(err, ErrUploadTicketInvalid) {
		t.Fatalf("past retention: %v", err)
	}
}

func TestInMemoryUploadTicketStore(t *testing.T) {
	exerciseUploadTicketStore(t, NewInMemoryStore(), nil)
}

// Run only against an explicitly designated disposable database.
func TestPostgresUploadTicketStore(t *testing.T) {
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
	exerciseUploadTicketStore(t, NewPostgresStore(db), func(userID, orgID string) {
		db.ExecContext(context.Background(), "DELETE FROM users WHERE id=$1", userID)
		db.ExecContext(context.Background(), "DELETE FROM organizations WHERE id=$1", orgID)
	})
}
