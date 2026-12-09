package database

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// Run only against an explicitly designated disposable database.
func TestPostgresChannelConnectionAndSingleWorkspace(t *testing.T) {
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
	store := NewPostgresStore(db)
	tenant := func(name string) (context.Context, *domain.Organization) {
		user := &domain.User{Email: newUUID() + "@real.test", FullName: name, PasswordHash: "h", IsActive: true}
		user, org, err := store.RegisterAccount(t.Context(), user, name)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			db.ExecContext(context.Background(), "DELETE FROM users WHERE id=$1", user.ID)
			db.ExecContext(context.Background(), "DELETE FROM organizations WHERE id=$1", org.ID)
		})
		return WithTenantContext(t.Context(), &domain.TenantContext{OrganizationID: org.ID, UserID: user.ID, OrgRole: domain.OrgRoleOwner}), org
	}
	ctxA, orgA := tenant("Workspace A")
	ctxB, _ := tenant("Workspace B")
	page := newUUID()

	if owner, err := store.FindChannelOrganization(ctxA, domain.PlatformFacebook, page); err != nil || owner != "" {
		t.Fatalf("free Page reported owner %q, err %v", owner, err)
	}
	conn, err := store.UpsertConnection(ctxA, &domain.ChannelConnection{Platform: domain.PlatformFacebook, AccountID: "fb-1", AccountName: "Nguyen Van A"})
	if err != nil {
		t.Fatal(err)
	}
	again, err := store.UpsertConnection(ctxA, &domain.ChannelConnection{Platform: domain.PlatformFacebook, AccountID: "fb-1", AccountName: "Nguyen Van A (renamed)"})
	if err != nil || again.ID != conn.ID {
		t.Fatalf("same Facebook account created a second connection: %v %v", again, err)
	}
	ch, err := store.UpsertChannel(ctxA, &domain.Channel{Name: "Page", ExternalID: page, Platform: domain.PlatformFacebook, EncryptedAccessToken: "x", TokenStatus: domain.TokenStatusActive, IsActive: true, ConnectionID: conn.ID})
	if err != nil {
		t.Fatal(err)
	}
	list, err := store.ListChannels(ctxA)
	if err != nil || len(list) != 1 || list[0].ConnectedAccountName != "Nguyen Van A (renamed)" || list[0].ConnectedAccountID != "fb-1" || list[0].ConnectionID != conn.ID {
		t.Fatalf("connection info not shown on the Page: %+v err %v", list, err)
	}
	// Reconnecting without a connection (manual token) keeps the recorded one.
	if _, err := store.UpsertChannel(ctxA, &domain.Channel{Name: "Page", ExternalID: page, Platform: domain.PlatformFacebook, EncryptedAccessToken: "y", TokenStatus: domain.TokenStatusActive, IsActive: true}); err != nil {
		t.Fatal(err)
	}
	if list, _ = store.ListChannels(ctxA); list[0].ConnectedAccountID != "fb-1" {
		t.Fatal("reconnect without a connection erased the recorded one")
	}
	conns, err := store.ListConnections(ctxA)
	if err != nil || len(conns) != 1 || conns[0].PageCount != 1 || conns[0].ActivePageCount != 1 || conns[0].Status != "HEALTHY" || len(conns[0].PageNames) != 1 {
		t.Fatalf("healthy connection summary wrong: %+v err %v", conns, err)
	}
	if err := store.UpdateChannelTokenStatus(ctxA, ch.ID, domain.TokenStatusExpired, time.Now()); err != nil {
		t.Fatal(err)
	}
	if conns, _ = store.ListConnections(ctxA); conns[0].Status != "EXPIRED" || conns[0].ExpiredPageCount != 1 {
		t.Fatalf("expired Page not reflected on its connection: %+v", conns)
	}
	// Another admin signs in: the Page moves to their connection.
	other, _ := store.UpsertConnection(ctxA, &domain.ChannelConnection{Platform: domain.PlatformFacebook, AccountID: "fb-2", AccountName: "Tran Thi B"})
	if _, err := store.UpsertChannel(ctxA, &domain.Channel{Name: "Page", ExternalID: page, Platform: domain.PlatformFacebook, EncryptedAccessToken: "z", TokenStatus: domain.TokenStatusActive, IsActive: true, ConnectionID: other.ID}); err != nil {
		t.Fatal(err)
	}
	conns, _ = store.ListConnections(ctxA)
	byAccount := map[string]domain.ChannelConnection{}
	for _, c := range conns {
		byAccount[c.AccountID] = c
	}
	if byAccount["fb-1"].PageCount != 0 || byAccount["fb-1"].Status != "NO_PAGES" || byAccount["fb-2"].PageCount != 1 || byAccount["fb-2"].Status != "HEALTHY" {
		t.Fatalf("Page did not move to the new connection: %+v", conns)
	}
	if owner, _ := store.FindChannelOrganization(ctxB, domain.PlatformFacebook, page); owner != orgA.ID {
		t.Fatalf("workspace B cannot see that the Page belongs to A: %q", owner)
	}
	if _, err := store.UpsertChannel(ctxB, &domain.Channel{Name: "Page", ExternalID: page, Platform: domain.PlatformFacebook, EncryptedAccessToken: "z", TokenStatus: domain.TokenStatusActive, IsActive: true}); err == nil {
		t.Fatal("the same Page was connected to a second workspace")
	}
}
