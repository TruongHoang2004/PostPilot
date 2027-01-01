package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/worker"
)

// handlePublishPostNow publishes an existing post at once: through the queue, or with `?sync=true` in this process,
// whose answer then carries the result. `?resend=true` sends a post again that may already be public. A post is not queued
// while its platform takes none from anybody, or no more from this workspace: the answer says until when.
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
	resend := r.URL.Query().Get("resend") == "true"
	if reason := refusePublishNow(post, resend); reason != "" {
		writeJSON(w, http.StatusConflict, map[string]any{"error": reason, "publication_unconfirmed": post.Unconfirmed()})
		return
	}
	anew := resend && post.MayGiveUp()
	if s.processor != nil {
		if wait := s.processor.AskAgain(ctx, post, anew); wait != nil {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "the platform takes no further post until " + wait.Until.Format(time.RFC3339),
				"reason": wait.Reason, "waiting_until": wait.Until, "publication_unconfirmed": post.Unconfirmed()})
			return
		}
	}
	// A post that is QUEUED already keeps its run: its job may still be waiting, and only one of the two can start it.
	if post.Status != domain.PostStatusQueued {
		at := time.Now().UTC()
		if post.MayGiveUp() && !anew {
			at = post.ScheduledAt // the platform is only asked: people look for the post there by the time it was due
		}
		// The person has decided: a client that goes away now must not hide from the audit entry that the post is queued.
		queued, err := s.store.QueuePost(context.WithoutCancel(ctx), post.ID, post.PublishRun, at)
		if errors.Is(err, domain.ErrRunConflict) {
			writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error()})
			return
		}
		if err != nil {
			s.logger.Error("Could not queue the post", "post_id", post.ID, "error", err)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "could not queue the post"})
			return
		}
		if needsResend(post) || anew {
			s.auditPost(ctx, "POST_RESEND", post)
		}
		post = queued
	}
	if r.URL.Query().Get("sync") == "true" && s.processor != nil && !anew {
		err := s.processor.PublishDirect(ctx, post)
		if !errors.Is(err, worker.ErrNotStarted) {
			s.writePublishResult(ctx, w, post, err)
			return
		}
	}
	job := post.Job(time.Now().UTC())
	job.Anew = anew
	if err := s.redis.EnqueuePublishJob(ctx, job); err != nil {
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
	case post.Status == domain.PostStatusQueued && post.MayGiveUp() && resend:
		return "the platform is about to be asked about the post; send it again if it does not confirm" // the job that is on its way would win
	case needsResend(post) && !resend:
		return "post may already be public; check the channel, then use resend=true to send it again"
	}
	return ""
}

// needsResend reports whether publishing the post now could put it on the platform twice. With a handle the run only goes on
// with that publication; if a person may give it up, resend does so unless the platform confirms it now.
func needsResend(post *domain.Post) bool { return post.Unconfirmed() && !post.HasPublishHandle() }

// auditPost records what a person did with a post, and the state it was in before: the post itself does not show any more
// that it may have been public. The action is done, so neither a client that has gone nor a failed entry stops it.
func (s *Server) auditPost(ctx context.Context, action string, before *domain.Post) {
	s.audit(ctx, action, "POST", before.ID, map[string]any{"previous_status": before.Status, "publication_unconfirmed": before.Unconfirmed()})
}

// audit records what a person has done, also when their client has gone meanwhile.
func (s *Server) audit(ctx context.Context, action, entity, id string, details map[string]any) {
	tc := domain.TenantFromContext(ctx)
	raw, _ := json.Marshal(details)
	entry := &domain.AuditLog{OrganizationID: tc.OrganizationID, UserID: &tc.UserID, Action: action, EntityType: entity, EntityID: id, Details: raw}
	if err := s.store.InsertAuditLog(context.WithoutCancel(ctx), entry); err != nil {
		s.logger.Warn("audit log write failed", "action", action, "entity_id", id, "error", err)
	}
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
