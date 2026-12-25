package worker

import (
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// Limits are the times of publishing. A run gives itself up (GiveUp) well before recovery takes its post (Ages.Running),
// so two processes never work on one post.
type Limits struct {
	Renew  time.Duration // a run renews its sign of life this often
	GiveUp time.Duration // a run without a successful renewal for this long ends itself

	RecoverEvery time.Duration
	RecoverFirst time.Duration // first recovery after the start and after a database error: living runs renew first
	Ages         domain.RecoveryAges

	Outcome time.Duration // storing how a run ended, repeated until then; longer than the store waits for a lock
	Stop    time.Duration // running runs may go on this long after Stop; then they are cut, and Outcome starts

	PollPlaces int           // workspaces polled at once
	PollPosts  int           // questions in one turn of a workspace
	PollTurn   time.Duration // no further question in a turn after this long
	PollLease  time.Duration // a post claimed by a poller is due again after this long; longer than one question can take
	PollCall   time.Duration // the platform call of one question
	LookAgain  time.Duration // the worker's second look at the files of a post, which can follow that call
	PollFor    time.Duration // a post that has waited this long is asked about once more; then a person decides

	PollPause time.Duration // a limited platform is asked again after this long at the latest

	HoldMin, HoldMax time.Duration // bounds of the wait a platform asks for when it takes no further publication
	WaitStep         time.Duration // a platform that refuses again and again is asked at least this often
	TellWait         time.Duration // the operators hear about a post that waits for its platform longer than this after it was due

	DirectRuns int           // runs at once for requests that wait for the result (?sync=true), per process
	DirectWait time.Duration // such a request waits this long; the run goes on

	// CommentDelays are the waits before each attempt at one comment: Meta may need a moment before a freshly published
	// post (especially video/reel) accepts comments.
	CommentDelays []time.Duration
}

// DefaultLimits are the production limits of the worker. Its process has 60 s to stop: 25 s for runs, 10 s for their
// outcomes, 20 s for refreshed credentials.
var DefaultLimits = Limits{
	Renew: 30 * time.Second, GiveUp: 4 * time.Minute,
	RecoverEvery: time.Minute, RecoverFirst: 5 * time.Minute,
	Ages:    domain.RecoveryAges{Running: 5 * time.Minute, Queued: 10 * time.Minute, TooLate: 24 * time.Hour},
	Outcome: 10 * time.Second, Stop: 25 * time.Second,
	PollPlaces: 8, PollPosts: 10, PollTurn: time.Minute, PollLease: 3 * time.Minute, PollCall: 30 * time.Second, LookAgain: 10 * time.Second, PollFor: 24 * time.Hour,
	PollPause: time.Hour, HoldMin: time.Minute, HoldMax: 24 * time.Hour, WaitStep: time.Hour, TellWait: time.Hour,
	DirectRuns: 4, DirectWait: 50 * time.Second,
	CommentDelays: []time.Duration{2 * time.Second, 8 * time.Second, 20 * time.Second},
}

// APILimits are the production limits of the API process. It has 30 s to stop: 10 s for runs, 10 s for their outcomes,
// and at the same time 20 s for refreshed credentials.
func APILimits() Limits {
	l := DefaultLimits
	l.Stop = 10 * time.Second
	return l
}
