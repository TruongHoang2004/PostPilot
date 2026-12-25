package worker

import (
	"context"
	"errors"
	"maps"
	"strings"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// Some platforms keep a post until the owner of the account posts it in their app. The operators are told once that it is
// their turn, and the platform is asked further whether it was done.

// errNotPosted ends the wait for the owner of the account.
var errNotPosted = errors.New("not posted by the owner of the account within 24 hours")

// toldKey is in the publish handle once the operators have been told. Keys that begin with a dot belong to the worker:
// adapters neither see nor replace them.
const toldKey = ".told"

// splitHandle parts a handle into what the adapter has saved and what the worker keeps with it.
func splitHandle(handle domain.PublishHandle) (adapters, workers domain.PublishHandle) {
	adapters, workers = domain.PublishHandle{}, domain.PublishHandle{}
	for name, value := range handle {
		if strings.HasPrefix(name, ".") {
			workers[name] = value
		} else {
			adapters[name] = value
		}
	}
	return adapters, workers
}

// handOver notes on a waiting post whom its platform waits for, and tells the operators. A message that does not get
// through is sent again with the next question; one whose mark is lost is sent twice, which is better than never.
func (p *Processor) handOver(ctx context.Context, r *run) {
	_, told := r.handle[toldKey]
	if told && r.post.PublicationState() == domain.PublicationHandedOver {
		return
	}
	exchanged := p.exchangedUntold(ctx, r)
	// Stored right before every message, also when the post has the note already: one that was cancelled since it was read
	// refuses it, and nobody is asked to post that one.
	if err := p.store.MarkPostHandedOver(ctx, r.post.ID, r.id); err != nil {
		p.logger.Warn("Could not store that the post was handed over", "post_id", r.post.ID, "error", err)
		return // it was cancelled just now, or the next question comes back to it
	}
	if told {
		return
	}
	if p.notifier.Enabled() {
		if err := p.notifyHandedOver(ctx, r.post, r.channel, exchanged); err != nil {
			return
		}
	}
	marked := maps.Clone(r.handle)
	marked[toldKey] = ""
	_ = p.storeHandle(ctx, r, marked) // logged there
}

// exchangedUntold looks at the files of an approved post once more, because its platform fetches them itself after the
// start. It reports whether one was written again after the approval, unless the operators have been told already where the
// post is: by then the platform had the file.
func (p *Processor) exchangedUntold(ctx context.Context, r *run) bool {
	if _, told := r.handle[toldKey]; told || r.post.ReviewedAt == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, p.limits.LookAgain) // a storage that does not answer must not hold the message back
	defer cancel()
	if !errors.Is(p.checkMedia(ctx, r.post), domain.ErrMediaChanged) {
		return false
	}
	p.logger.Warn("A file was written again after the approval; the platform may have fetched either one", "post_id", r.post.ID)
	return true
}

// remarkExchange tells of such a file together with a post that is out, if nobody could be told before: its owner can be
// faster than the next question.
func (p *Processor) remarkExchange(ctx context.Context, r *run, publisher domain.PublisherPort, outcome *domain.PublishResult) {
	if desc := publisher.Describe(); desc.OwnMediaOnly && !desc.SendsFiles && p.exchangedUntold(ctx, r) {
		outcome.Remark = strings.TrimSpace(outcome.Remark + "\n⚠️ Tệp bị thay sau khi duyệt, xem lại video đã đăng")
	}
}

// overdue ends the wait of a post. handedOver: PostPilot knows what it was for.
func overdue(r *run, handedOver bool) *ending {
	message, reason := domain.NotConfirmedMessage, errNotConfirmed
	if handedOver {
		message, reason = domain.NotPostedMessage, errNotPosted
	}
	return &ending{store: domain.RunFailure{RetryCount: r.attempt, Message: message}, err: reason, alert: alertUnknown, reason: reason}
}
