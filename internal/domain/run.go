package domain

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// A run is one attempt to publish a post. A post in flight carries the random id of its run: the id is new when the
// post is queued, started, edited, ends a run or is taken over by recovery. An id is started at most once, and only its
// holder writes the outcome, so an old job or a late worker never touches a post that has moved on.

// ErrRunConflict: the post is not in the run the caller names any more.
var ErrRunConflict = errors.New("post was started or changed by someone else")

// ErrMaybeStored: the change of a post was sent, but the database did not confirm it.
var ErrMaybeStored = errors.New("the change may not have been stored")

// ErrPostNotFound: the workspace has no such post.
var ErrPostNotFound = errors.New("post not found")

// NewRunID returns a new random run id.
func NewRunID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // never fails: crypto/rand ends the process instead
	return hex.EncodeToString(b)
}

// RunFailure ends a run without a published post. The post becomes FAILED, waiting for NextRetryAt if it is set.
type RunFailure struct {
	// NewRun replaces the run id. The caller makes it once, before the first try: when the answer of a write is lost,
	// the same id in the row means that the write has happened. Empty: the store makes one.
	NewRun      string
	RetryCount  int
	NextRetryAt *time.Time
	Code        int
	Message     string
	// OutcomeUnknown: the post may be public. Once stored it stays until the post is PUBLISHED.
	OutcomeUnknown bool
	// DropHandle: the publication is dead or the platform does not know it any more. Otherwise a stored handle is kept, and
	// the next attempt continues that publication.
	DropHandle bool
}

// Publication is what a run that published the post stores.
type Publication struct {
	Run            string // the run that published it
	NewRun         string // as in RunFailure
	ExternalPostID string // empty: the platform gave none, and the handle is kept
	PublishedAt    time.Time
}

// AwaitingPost is a post in AWAITING_PLATFORM whose platform has to be asked now.
type AwaitingPost struct {
	Post   *Post
	Waited time.Duration // since it entered the status, by the clock of the store
}

// PublishRecord is the answer to a Publication.
type PublishRecord struct {
	Changed bool // this call, or an earlier try with the same NewRun, made the post PUBLISHED
	// Held: the post was still in the run that published it. Changed and Held are also set together with an error when
	// the write may have happened.
	Held bool
	// Repeated: it was an earlier try. What it saw is gone, so Held is assumed.
	Repeated       bool
	ExternalPostID string // the id the post has now
}

// RecoveryAges say when a post counts as abandoned. All are measured with the clock of the store.
type RecoveryAges struct {
	Running time.Duration // PROCESSING without a sign of life
	Queued  time.Duration // QUEUED and not renewed: its job is lost
	TooLate time.Duration // QUEUED this long after it was due: not published any more
}

// RecoveryAction is what recovery did with a post.
type RecoveryAction int

const (
	RecoveredCut    RecoveryAction = iota + 1 // the run was cut and has ended
	RecoveredQueued                           // still QUEUED in the same run: its job must be pushed again
	RecoveredLate                             // was QUEUED for too long and has ended
)

// RecoveredPost is a post recovery has changed.
type RecoveredPost struct {
	Action RecoveryAction
	Post   Post // id, workspace, channel, tier, status, counters, NextRetryAt, run, OutcomeUnknown and handle only
}

// Texts recovery stores as the last error.
const (
	RecoveredCutMessage         = "outcome unknown: the run was interrupted"
	RecoveredOpenMessage        = "the run was interrupted while the platform was working on the post"
	RecoveredLateMessage        = "stuck in the queue for more than 24 hours; nothing was sent"
	RecoveredLateUnknownMessage = "outcome unknown: stuck in the queue for more than 24 hours after an earlier attempt"
)

// PublicationState is what PostPilot knows about a publication that is open at the platform, beyond the status of the post.
type PublicationState string

const (
	// PublicationNotConfirmed: the platform had 24 hours, or refuses to say more. Only a person can go on: they have it
	// asked again, or have the post sent again.
	PublicationNotConfirmed PublicationState = "NOT_CONFIRMED"
	// PublicationHandedOver: the platform waits for the owner of the account, who has to post it there.
	PublicationHandedOver PublicationState = "HANDED_OVER"
	// PublicationNotPosted: it has waited for them for 24 hours. A person can go on as with NOT_CONFIRMED.
	PublicationNotPosted PublicationState = "NOT_POSTED"
)

// The state is read from the last error, which a question that brings nothing new leaves as it is.
const (
	NotConfirmed        = "outcome unknown: not confirmed" // how it begins, that of NOT_POSTED too
	NotConfirmedMessage = NotConfirmed + " within 24 hours"
	NotPostedMessage    = NotConfirmed + ": the owner of the account has not posted it within 24 hours"
	HandedOverMessage   = "handed over: the owner of the account has to post it" // of a waiting post, so it is no error
)

// NotConfirmedBecause is the last error of a post whose platform refuses to say what became of the publication.
func NotConfirmedBecause(refusal string) string { return NotConfirmed + ": " + refusal }

// PublicationState returns "" when there is nothing to add to the status.
func (p *Post) PublicationState() PublicationState {
	switch {
	case !p.HasPublishHandle() || p.IsTerminal():
		return ""
	case p.LastErrorMessage == NotPostedMessage:
		return PublicationNotPosted
	case strings.HasPrefix(p.LastErrorMessage, NotConfirmed):
		return PublicationNotConfirmed
	case p.Status == PostStatusAwaitingPlatform && p.LastErrorMessage == HandedOverMessage:
		return PublicationHandedOver
	}
	return ""
}

// MayGiveUp reports whether a person may have the post sent again although a publication is open: waiting does not help.
func (p *Post) MayGiveUp() bool {
	state := p.PublicationState()
	return state == PublicationNotConfirmed || state == PublicationNotPosted
}

// WaitedOut reports whether PostPilot has waited for the open publication as long as it does.
func (p *Post) WaitedOut() bool {
	return p.MayGiveUp() && (p.LastErrorMessage == NotConfirmedMessage || p.LastErrorMessage == NotPostedMessage)
}

// Job is the queue message for the run the post is queued in.
func (p *Post) Job(now time.Time) PublishJobPayload {
	return PublishJobPayload{OrganizationID: p.OrganizationID, PostID: p.ID, ChannelID: p.ChannelID, QueueTier: p.QueueTier,
		Attempt: p.RetryCount + 1, EnqueuedAt: now, RunID: p.PublishRun}
}

// Fits reports whether the job still stands for the post. A job from before runs existed carries no id: it fits only a
// post that was queued before them too, and only the attempt it was made for.
func (j PublishJobPayload) Fits(p *Post) bool {
	return p.Status == PostStatusQueued && j.RunID == p.PublishRun && (j.RunID != "" || j.Attempt == p.RetryCount+1)
}

// MayBePublic reports whether an earlier run could have published the post without PostPilot knowing. An open
// publication counts: the platform may finish it at any time.
func (p *Post) MayBePublic() bool { return p.OutcomeUnknown || p.HasPublishHandle() }

// HasPublishHandle reports whether a publication is open at the platform. The next run continues it, so it cannot post
// twice.
func (p *Post) HasPublishHandle() bool { return p.EncryptedPublishHandle != "" }

// RetryDelay is the wait before attempt+1.
func RetryDelay(attempt int) time.Duration {
	switch attempt {
	case 1:
		return time.Minute
	case 2:
		return 5 * time.Minute
	}
	return 15 * time.Minute
}

// Unconfirmed reports whether a person has to check the platform before the post is sent again.
func (p *Post) Unconfirmed() bool {
	return p.MayBePublic() && (p.Status == PostStatusFailed || p.Status == PostStatusQueued)
}

// MarshalJSON adds what follows from other fields, so that no response can carry an outdated value of it.
func (p Post) MarshalJSON() ([]byte, error) {
	type plain Post
	return json.Marshal(struct {
		plain
		PublicationUnconfirmed bool             `json:"publication_unconfirmed"`
		PublicationState       PublicationState `json:"publication_state,omitempty"`
		WaitingUntil           *time.Time       `json:"waiting_until,omitempty"`
	}{plain(p), p.Unconfirmed(), p.PublicationState(), p.WaitingUntil()})
}
