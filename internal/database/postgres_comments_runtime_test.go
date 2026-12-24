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

// TestPostgresCommentAttachments exercises post_comments / comment_attachments against a disposable
// PostgreSQL (POSTPILOT_TEST_DATABASE_URL). Skipped otherwise; never reads DATABASE_URL.
func TestPostgresCommentAttachments(t *testing.T) {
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
		user := &domain.User{Email: newUUID() + "@comments.test", FullName: name, PasswordHash: "h", IsActive: true}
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
	asset, err := store.CreateMediaAsset(ctx, &domain.MediaAsset{FileName: "a.jpg", StorageKey: newUUID(), PublicURL: "https://cdn.example/a.jpg", MimeType: "image/jpeg"})
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := store.CreateMediaAsset(other, &domain.MediaAsset{FileName: "f.jpg", StorageKey: newUUID(), PublicURL: "https://cdn.example/f.jpg", MimeType: "image/jpeg"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetMediaAsset(ctx, foreign.ID); err == nil {
		t.Fatal("GetMediaAsset must not return another tenant's asset")
	}
	at := time.Date(2030, 1, 10, 9, 0, 0, 0, time.UTC)

	// A foreign asset inserts no attachment row, so the whole post creation fails.
	if _, err := store.CreatePost(ctx, &domain.Post{ChannelID: ch.ID, Content: "x", Status: domain.PostStatusScheduled, ScheduledAt: at,
		Comments: []domain.PostComment{{Content: "c", Attachments: []domain.CommentAttachment{{MediaAssetID: foreign.ID}}}}}); err == nil {
		t.Fatal("attachment referencing another tenant's asset must fail")
	}

	post, err := store.CreatePost(ctx, &domain.Post{ChannelID: ch.ID, Content: "x", Status: domain.PostStatusScheduled, ScheduledAt: at,
		Comments: []domain.PostComment{{Content: "first https://a.io https://b.io", Attachments: []domain.CommentAttachment{{MediaAssetID: asset.ID}}}, {Content: "second"}}})
	if err != nil {
		t.Fatal(err)
	}
	comments, err := store.ListPostComments(ctx, post.ID)
	if err != nil || len(comments) != 2 || len(comments[0].Attachments) != 1 || comments[0].Attachments[0].URL != asset.PublicURL || len(comments[1].Attachments) != 0 {
		t.Fatalf("comments must round-trip with the resolved attachment, got %+v err=%v", comments, err)
	}
	if got, _ := store.ListPostComments(other, post.ID); len(got) != 0 {
		t.Fatalf("another tenant must not see the comments, got %+v", got)
	}

	// Editing replaces the whole list in one transaction; a foreign asset leaves post and comments as they were.
	text, bad := "changed", []domain.CommentDraft{{Content: "c", Attachments: []domain.CommentAttachment{{MediaAssetID: foreign.ID}}}}
	if _, err := store.UpdatePost(ctx, post.ID, domain.PostPatch{Content: &text, Comments: &bad}); err == nil {
		t.Fatal("editing with another tenant's asset must fail")
	}
	if p, _ := store.GetPostByID(ctx, post.ID); p == nil || p.Content != "x" {
		t.Fatalf("a failed edit must not change the post, got %+v", p)
	}
	if kept, _ := store.ListPostComments(ctx, post.ID); len(kept) != 2 {
		t.Fatalf("a failed edit must keep the comments, got %+v", kept)
	}
	edited := []domain.CommentDraft{{Content: "edited", Attachments: []domain.CommentAttachment{{MediaAssetID: asset.ID}}}}
	if up, err := store.UpdatePost(ctx, post.ID, domain.PostPatch{Comments: &edited}); err != nil || len(up.Comments) != 1 || up.Comments[0].Attachments[0].URL != asset.PublicURL {
		t.Fatalf("editing must return the new comments, got %+v err=%v", up, err)
	}
	comments, err = store.ListPostComments(ctx, post.ID)
	if err != nil || len(comments) != 1 || comments[0].Content != "edited" || comments[0].Status != domain.CommentPending {
		t.Fatalf("editing must replace every comment, got %+v err=%v", comments, err)
	}

	// While the comment is not posted, the asset cannot be deleted.
	if _, err := db.ExecContext(ctx, "DELETE FROM media_assets WHERE id=$1", asset.ID); err == nil {
		t.Fatal("deleting an asset used by a pending comment must fail")
	}
	if err := store.SetPostCommentResult(ctx, comments[0].ID, domain.CommentFailed, "", "boom"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "DELETE FROM media_assets WHERE id=$1", asset.ID); err == nil {
		t.Fatal("deleting an asset used by a failed (retryable) comment must fail")
	}
	// A manual retry claims a FAILED comment once; a concurrent second claim gets nothing.
	if ok, err := store.ClaimFailedComment(ctx, comments[0].ID); err != nil || !ok {
		t.Fatalf("claiming a failed comment must succeed, ok=%v err=%v", ok, err)
	}
	if ok, _ := store.ClaimFailedComment(ctx, comments[0].ID); ok {
		t.Fatal("a comment already claimed must not be claimed twice")
	}
	if ok, _ := store.ClaimFailedComment(other, comments[0].ID); ok {
		t.Fatal("another tenant must not claim the comment")
	}

	// Once posted, the platform holds its own copy: the delete succeeds and the attachment stays, unlinked.
	if err := store.SetPostCommentResult(ctx, comments[0].ID, domain.CommentPosted, "fb_1", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "DELETE FROM media_assets WHERE id=$1", asset.ID); err != nil {
		t.Fatalf("deleting the asset of a posted comment must succeed: %v", err)
	}
	comments, err = store.ListPostComments(ctx, post.ID)
	if err != nil || len(comments[0].Attachments) != 1 || comments[0].Attachments[0].MediaAssetID != "" || comments[0].Attachments[0].URL != "" || comments[0].Status != domain.CommentPosted {
		t.Fatalf("posted comment must keep an unlinked attachment, got %+v err=%v", comments, err)
	}
}

// TestPostgresLibraryItemComments covers comments owned by a content-library item.
func TestPostgresLibraryItemComments(t *testing.T) {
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
	user := &domain.User{Email: newUUID() + "@library-comments.test", FullName: "L", PasswordHash: "h", IsActive: true}
	user, org, err := store.RegisterAccount(t.Context(), user, "L")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.ExecContext(context.Background(), "DELETE FROM organizations WHERE id=$1", org.ID)
		_, _ = db.ExecContext(context.Background(), "DELETE FROM users WHERE id=$1", user.ID)
	})
	ctx := WithTenantContext(t.Context(), &domain.TenantContext{OrganizationID: org.ID, UserID: user.ID, OrgRole: domain.OrgRoleOwner})
	asset, err := store.CreateMediaAsset(ctx, &domain.MediaAsset{FileName: "a.jpg", StorageKey: newUUID(), PublicURL: "https://cdn.example/l.jpg", MimeType: "image/jpeg"})
	if err != nil {
		t.Fatal(err)
	}

	item, err := store.CreateLibraryItem(ctx, &domain.LibraryItem{Content: "x", MediaType: domain.MediaTypeNone,
		Comments: []domain.PostComment{{Content: "one", Attachments: []domain.CommentAttachment{{MediaAssetID: asset.ID}}}, {Content: "two"}}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := store.ListLibraryItemComments(ctx, item.ID)
	if err != nil || len(got) != 2 || got[0].LibraryItemID != item.ID || got[0].PostID != "" || got[0].Attachments[0].URL != asset.PublicURL {
		t.Fatalf("library comments must round-trip, got %+v err=%v", got, err)
	}

	// A library comment is never posted, so it keeps protecting its image.
	if _, err := db.ExecContext(ctx, "DELETE FROM media_assets WHERE id=$1", asset.ID); err == nil {
		t.Fatal("deleting an image used by a library comment must fail")
	}

	// Editing with comments replaces them atomically; a foreign asset rolls the whole edit back.
	title := "edited"
	bad := []domain.CommentDraft{{Content: "bad", Attachments: []domain.CommentAttachment{{MediaAssetID: newUUID()}}}}
	if _, err := store.UpdateLibraryItem(ctx, item.ID, domain.LibraryPatch{Title: &title, Comments: &bad}); err == nil {
		t.Fatal("an edit with an unknown asset must fail")
	}
	if again, _ := store.GetLibraryItem(ctx, item.ID); again.Title == title {
		t.Fatal("a failed edit must not change the item")
	}
	if kept, _ := store.ListLibraryItemComments(ctx, item.ID); len(kept) != 2 {
		t.Fatalf("a failed edit must keep the old comments, got %+v", kept)
	}
	one := []domain.CommentDraft{{Content: "only"}}
	if _, err := store.UpdateLibraryItem(ctx, item.ID, domain.LibraryPatch{Comments: &one}); err != nil {
		t.Fatal(err)
	}
	if after, _ := store.ListLibraryItemComments(ctx, item.ID); len(after) != 1 || after[0].Content != "only" {
		t.Fatalf("edit must replace the comments, got %+v", after)
	}

	// Exactly one owner per comment.
	if _, err := db.ExecContext(ctx, "INSERT INTO post_comments (organization_id, content) VALUES ($1, 'orphan')", org.ID); err == nil {
		t.Fatal("a comment without owner must violate post_comments_one_owner")
	}

	// Deleting the item removes its comments.
	if err := store.DeleteLibraryItem(ctx, item.ID); err != nil {
		t.Fatal(err)
	}
	var left int
	_ = db.QueryRowContext(ctx, "SELECT COUNT(*) FROM post_comments WHERE library_item_id=$1", item.ID).Scan(&left)
	if left != 0 {
		t.Fatalf("deleting the item must cascade to its comments, %d left", left)
	}
}
