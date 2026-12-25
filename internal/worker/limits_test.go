package worker

import (
	"testing"
	"time"
)

// The production times depend on each other: a change of one of them can let two processes publish one post, or let a
// process be killed before it has stored an outcome.
func TestProductionLimits(t *testing.T) {
	const (
		lockWait    = 5 * time.Second  // of the store, for a row
		token       = 60 * time.Second // of a channel: a slot 15 s, its lock 15 s, the platform 10 s, the write 15 s, once more 5 s
		telegram    = 10 * time.Second // for one message
		credentials = 20 * time.Second // both programs wait this long for refreshed credentials when they stop
		workerGrace = 60 * time.Second // the time a process has between SIGTERM and SIGKILL
		apiGrace    = 30 * time.Second
		apiAnswer   = 90 * time.Second // WriteTimeout of the API server
	)
	for name, l := range map[string]Limits{"worker": DefaultLimits, "api": APILimits()} {
		// The longest one: a token, the call, another token because the platform refuses the first, the message about the
		// channel, and the end of a post that has waited long enough. Or a video has reached the inbox: its file, the note,
		// the message, its mark and the plan.
		question := token + l.PollCall + max(token+telegram+l.Outcome+lockWait, l.LookAgain+lockWait+telegram+l.Outcome+lockWait+lockWait)
		for rule, ok := range map[string]bool{
			"a run misses several renewals before it gives up":                       4*l.Renew <= l.GiveUp,
			"a run has given up and stored its outcome before recovery takes a post": l.GiveUp+l.Outcome < l.Ages.Running,
			"living runs renew before the first recovery":                            l.RecoverFirst >= l.Ages.Running,
			"a queued post is not taken for lost before a running one":               l.Ages.Running < l.Ages.Queued && l.Ages.Queued < l.Ages.TooLate,
			"an outcome is tried again after a wait for a lock":                      l.Outcome > lockWait,
			"a question ends before another poller may ask it":                       l.LookAgain >= time.Second && question < l.PollLease,
			"a turn of polls has places and posts":                                   l.PollPlaces > 0 && l.PollPosts > 0 && l.PollTurn > l.PollCall,
			"a request is answered before the server closes it":                      l.DirectRuns > 0 && l.DirectWait+l.Outcome < apiAnswer,
		} {
			if !ok {
				t.Errorf("%s: not true: %s (%+v)", name, rule, l)
			}
		}
	}
	// These are in the approved behaviour, and the alerts say "24 giờ".
	if l := DefaultLimits; l.Ages.Running != 5*time.Minute || l.Ages.Queued != 10*time.Minute || l.Ages.TooLate != 24*time.Hour || l.RecoverEvery != time.Minute ||
		l.PollFor != 24*time.Hour || l.Stop != 25*time.Second || l.DirectWait != 50*time.Second {
		t.Errorf("not what the owner has approved: %+v", l)
	}
	if l := DefaultLimits; l.Stop+l.Outcome+credentials > workerGrace {
		t.Errorf("the worker is killed before it has stopped: %s", l.Stop+l.Outcome+credentials)
	}
	if l := APILimits(); max(l.Stop+l.Outcome, credentials) >= apiGrace {
		t.Errorf("the API is killed before it has stopped: %s", l.Stop+l.Outcome)
	}
}
