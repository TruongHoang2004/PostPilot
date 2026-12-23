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

// TestPostgresPageHealthStats exercises channel_daily_stats / post_stats against a disposable
// PostgreSQL (POSTPILOT_TEST_DATABASE_URL). Skipped otherwise; never reads DATABASE_URL.
func TestPostgresPageHealthStats(t *testing.T) {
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
	newTenant := func(name string) context.Context {
		user := &domain.User{Email: newUUID() + "@health.test", FullName: name, PasswordHash: "h", IsActive: true}
		user, org, err := store.RegisterAccount(t.Context(), user, name)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = db.ExecContext(context.Background(), "DELETE FROM organizations WHERE id=$1", org.ID)
			_, _ = db.ExecContext(context.Background(), "DELETE FROM users WHERE id=$1", user.ID)
		})
		return WithTenantContext(t.Context(), &domain.TenantContext{OrganizationID: org.ID, UserID: user.ID, OrgRole: domain.OrgRoleOwner})
	}
	ctx, other := newTenant("A"), newTenant("B")
	ch, err := store.UpsertChannel(ctx, &domain.Channel{Name: "A", ExternalID: newUUID(), Platform: domain.PlatformFacebook, EncryptedAccessToken: "x", TokenStatus: domain.TokenStatusActive, IsActive: true})
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2030, 1, 10, 9, 0, 0, 0, time.UTC)
	post, err := store.CreatePost(ctx, &domain.Post{ChannelID: ch.ID, Content: "hi", MediaType: domain.MediaTypeNone, Status: domain.PostStatusScheduled, ScheduledAt: at, MaxRetries: 3})
	if err != nil {
		t.Fatal(err)
	}

	// Daily snapshots: one row per day, the last write of a day wins, other tenants write nothing.
	for _, s := range []domain.ChannelDailyStat{
		{ChannelID: ch.ID, Date: "2030-01-09", Followers: 90, Fans: 80, CapturedAt: at.Add(-24 * time.Hour)},
		{ChannelID: ch.ID, Date: "2030-01-10", Followers: 99, Fans: 88, CapturedAt: at},
		{ChannelID: ch.ID, Date: "2030-01-10", Followers: 100, Fans: 89, CapturedAt: at.Add(time.Hour)},
	} {
		if err := store.UpsertChannelDailyStat(ctx, &s); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.UpsertChannelDailyStat(other, &domain.ChannelDailyStat{ChannelID: ch.ID, Date: "2030-01-11", Followers: 1, CapturedAt: at}); err != nil {
		t.Fatal(err)
	}
	daily, err := store.ListChannelDailyStats(ctx, ch.ID, at.AddDate(0, 0, -5))
	if err != nil {
		t.Fatal(err)
	}
	if len(daily) != 2 || daily[0].Date != "2030-01-09" || daily[1].Followers != 100 || daily[1].Fans != 89 || !daily[1].CapturedAt.Equal(at.Add(time.Hour)) {
		t.Fatalf("daily stats %+v", daily)
	}
	if foreign, _ := store.ListChannelDailyStats(other, ch.ID, at.AddDate(0, 0, -5)); len(foreign) != 0 {
		t.Fatalf("another tenant read the snapshots: %+v", foreign)
	}

	// Post stats: upsert round-trips including missing_since; other tenants neither read nor write.
	since := at.Add(2 * time.Hour)
	st := domain.PostStat{PostID: post.ID, Reactions: 3, Comments: 2, Shares: 1, MissingChecks: 2, MissingSince: &since, CheckedAt: since}
	if err := store.UpsertPostStat(ctx, &st); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertPostStat(other, &domain.PostStat{PostID: post.ID, Reactions: 999, CheckedAt: at}); err != nil {
		t.Fatal(err)
	}
	got, err := store.ListPostStats(ctx, []string{post.ID, "not-a-uuid"})
	if err != nil {
		t.Fatal(err)
	}
	g := got[post.ID]
	if g.Reactions != 3 || g.Comments != 2 || g.Shares != 1 || g.MissingChecks != 2 || g.MissingSince == nil ||
		!g.MissingSince.Equal(since) || g.ChannelID != ch.ID || !g.CheckedAt.Equal(since) {
		t.Fatalf("post stat %+v", g)
	}
	st.MissingSince, st.MissingChecks, st.Reactions = nil, 0, 4
	if err := store.UpsertPostStat(ctx, &st); err != nil {
		t.Fatal(err)
	}
	if got, _ = store.ListPostStats(ctx, []string{post.ID}); got[post.ID].MissingSince != nil || got[post.ID].Reactions != 4 {
		t.Fatalf("update must clear missing_since: %+v", got[post.ID])
	}
	if foreign, _ := store.ListPostStats(other, []string{post.ID}); len(foreign) != 0 {
		t.Fatalf("another tenant read the post stats: %+v", foreign)
	}
}
