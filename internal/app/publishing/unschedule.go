package publishing

import (
	"context"
	"net/http"
	"slices"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// Unschedule cancels a waiting post and returns its content as a draft in the library. The source item is
// reused only when it still matches the post and no other waiting post uses it; otherwise the post gets its
// own draft, so every card keeps an independent life.
func (s *Service) Unschedule(ctx context.Context, postID string) (*domain.LibraryItem, *Error) {
	tc := domain.TenantFromContext(ctx)
	post, err := s.store.GetPostByID(ctx, postID)
	if err != nil || post == nil {
		return nil, fail(http.StatusNotFound, "post not found")
	}
	role, ok := s.perms.ResolveChannelPermission(ctx, post.ChannelID)
	if !ok || !tc.CanCreatePost(role) {
		return nil, fail(http.StatusForbidden, "forbidden: insufficient permission to unschedule posts on this channel")
	}
	if post.Unconfirmed() {
		return nil, fail(http.StatusConflict, "post may already be public and cannot become a draft again; check the channel first")
	}
	if !post.CanUnschedule() {
		return nil, fail(http.StatusConflict, "post cannot be unscheduled in status %s", post.Status)
	}
	// Cancel first: whatever happens next, the post must no longer be published.
	if err := s.store.UnschedulePost(ctx, post.ID); err != nil {
		return nil, fail(http.StatusConflict, "post changed state and can no longer be unscheduled")
	}
	s.audit(ctx, "POST_UNSCHEDULE", "POST", post.ID, map[string]any{"previous_status": post.Status, "scheduled_at": post.ScheduledAt})

	postComments, err := s.store.ListPostComments(ctx, post.ID)
	if err != nil {
		return nil, s.storageFailure("loading the post comments", err)
	}
	if post.LibraryItemID != "" {
		if item, err := s.store.GetLibraryItem(ctx, post.LibraryItemID); err == nil && !item.Archived() && sameContent(item, post) && s.sameOptions(item, post) && s.sameComments(ctx, item.ID, postComments) {
			free, err := s.store.QueryLibraryItems(ctx, domain.LibraryQuery{Unscheduled: true, Search: item.Content, Limit: domain.MaxLibraryQueryLimit})
			if err == nil && slices.ContainsFunc(free, func(f domain.LibraryItem) bool { return f.ID == item.ID }) {
				return item, nil
			}
		}
	}
	created, err := s.store.CreateLibraryItem(ctx, &domain.LibraryItem{ChannelID: post.ChannelID, Content: post.Content, LinkURL: post.LinkURL, MediaType: post.MediaType, MediaURLs: post.MediaURLs,
		PlatformOptions: post.PlatformOptions, Comments: toPostComments(domain.CommentDrafts(postComments)), CreatedBy: tc.UserID})
	if err != nil {
		return nil, s.storageFailure("saving the unscheduled post as a draft", err)
	}
	return created, nil
}

func sameContent(item *domain.LibraryItem, post *domain.Post) bool {
	return item.Content == post.Content && item.LinkURL == post.LinkURL && item.MediaType == post.MediaType && slices.Equal(item.MediaURLs, post.MediaURLs)
}

// sameComments reports whether the library item's comments match the post's (text and attached assets, in order).
func (s *Service) sameComments(ctx context.Context, itemID string, postComments []domain.PostComment) bool {
	itemComments, err := s.store.ListLibraryItemComments(ctx, itemID)
	if err != nil {
		return false
	}
	return slices.EqualFunc(domain.CommentDrafts(itemComments), domain.CommentDrafts(postComments), func(a, b domain.CommentDraft) bool {
		return a.Content == b.Content && slices.EqualFunc(a.Attachments, b.Attachments, func(x, y domain.CommentAttachment) bool { return x.MediaAssetID == y.MediaAssetID })
	})
}
