package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/worker"
)

// handlePublishPostNow publishes an existing post at once: through the queue, or with `?sync=true` in this process,
// whose answer then carries the result. `?resend=true` sends a post again that may already be public.
func (s *Server) handlePublishPostNow(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	post, err := s.store.GetPostByID(ctx, r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "post not found"})
		return
	}
	if post.Status == domain.PostStatusPendingApproval || post.Status == domain.PostStatusRejected {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"error": "post status is " + post.Status + "; cannot be published directly without approval",
		})
		return
	}
	if post.IsTerminal() {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": "post is already in terminal state (" + post.Status + ")",
		})
		return
	}
	// Publishing an existing post at once skips the schedule, so it needs the approver tier.
	if !s.requireChannelRole(w, r, post.ChannelID, domain.CanApprovePost, "insufficient permissions to publish post directly") {
		return
	}
	if reason := refusePublishNow(post, r.URL.Query().Get("resend") == "true"); reason != "" {
		writeJSON(w, http.StatusConflict, map[string]any{"error": reason, "publication_unconfirmed": post.Unconfirmed()})
		return
	}
	// A post that is QUEUED already keeps its run: its job may still be waiting, and only one of the two can start it.
	if post.Status != domain.PostStatusQueued {
		queued, err := s.store.QueuePost(ctx, post.ID, post.PublishRun, time.Now().UTC())
		if errors.Is(err, domain.ErrRunConflict) {
			writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error()})
			return
		}
		if err != nil {
			s.logger.Error("Could not queue the post", "post_id", post.ID, "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "could not queue the post"})
			return
		}
		post = queued
	}
	if r.URL.Query().Get("sync") == "true" && s.processor != nil {
		err := s.processor.PublishDirect(ctx, post)
		if !errors.Is(err, worker.ErrNotStarted) {
			s.writePublishResult(ctx, w, post, err)
			return
		}
	}
	if err := s.redis.EnqueuePublishJob(ctx, post.Job(time.Now().UTC())); err != nil {
		s.logger.Error("Could not push the job; recovery will push it", "post_id", post.ID, "error", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "queue unavailable; the post stays queued and will be published when the queue is back"})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"message":    "Post enqueued to priority queue (" + post.QueueTier + ")",
		"post_id":    post.ID,
		"queue_tier": post.QueueTier,
	})
}

// refusePublishNow says why an approver cannot publish the post now; "" = they can.
func refusePublishNow(post *domain.Post, resend bool) string {
	switch {
	case post.Status == domain.PostStatusDraft:
		return "a draft cannot be published directly; schedule it or submit it for approval"
	case post.Status == domain.PostStatusProcessing:
		return "post is already being published"
	case post.Status == domain.PostStatusAwaitingPlatform:
		return "the platform is still processing the post"
	case post.Unconfirmed() && !post.HasPublishHandle() && !resend: // with a handle the run only goes on with that publication
		return "post may already be public; check the channel, then use resend=true to send it again"
	}
	return ""
}

// writePublishResult answers a request that waited for the result of a run.
func (s *Server) writePublishResult(ctx context.Context, w http.ResponseWriter, post *domain.Post, err error) {
	ctx = context.WithoutCancel(ctx)
	if updated, getErr := s.store.GetPostByID(ctx, post.ID); getErr == nil {
		post = updated
	}
	logs, _ := s.store.ListPublishLogsByPost(ctx, post.ID)
	code, answer := http.StatusOK, map[string]any{"post": post, "publish_logs": logs}
	switch {
	case errors.Is(err, worker.ErrStillRunning):
		code, answer["message"] = http.StatusAccepted, "Post is still being published"
	case errors.Is(err, domain.ErrRunConflict):
		code, answer["error"] = http.StatusConflict, err.Error()
	case err != nil && post.Status != domain.PostStatusPublished: // PUBLISHED may be stored although the run got no answer
		// A run that has no stored ending may have published the post: nobody may take this answer for "not published".
		ended := post.Status == domain.PostStatusFailed || post.IsTerminal()
		code, answer["error"], answer["publication_unconfirmed"] = http.StatusBadGateway, err.Error(), post.Unconfirmed() || !ended
	case post.Status == domain.PostStatusAwaitingPlatform:
		code, answer["message"] = http.StatusAccepted, "The platform is still processing the post"
	default:
		answer["message"] = "Post published directly successfully"
	}
	writeJSON(w, code, answer)
}
