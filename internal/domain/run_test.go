package domain

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
)

// What people and other parts of PostPilot may do with a post the platform is working on, or nobody has confirmed.
func TestOpenAndUnconfirmedPosts(t *testing.T) {
	type rights struct{ terminal, cancel, unschedule, review, resubmit, edit, unconfirmed bool }
	for name, tc := range map[string]struct {
		post Post
		want rights
	}{
		"waiting for the platform":  {Post{Status: PostStatusAwaitingPlatform, EncryptedPublishHandle: "sealed"}, rights{}},
		"failed":                    {Post{Status: PostStatusFailed}, rights{cancel: true, unschedule: true, edit: true}},
		"failed, unknown":           {Post{Status: PostStatusFailed, OutcomeUnknown: true}, rights{cancel: true, unconfirmed: true}},
		"failed, open publication":  {Post{Status: PostStatusFailed, EncryptedPublishHandle: "sealed"}, rights{cancel: true, unconfirmed: true}},
		"queued, open publication":  {Post{Status: PostStatusQueued, EncryptedPublishHandle: "sealed"}, rights{cancel: true, unconfirmed: true}},
		"published without an id":   {Post{Status: PostStatusPublished, EncryptedPublishHandle: "sealed"}, rights{terminal: true}},
		"cancelled, unknown before": {Post{Status: PostStatusCancelled, OutcomeUnknown: true}, rights{terminal: true}},
	} {
		p := tc.post
		if got := (rights{p.IsTerminal(), p.CanCancel(), p.CanUnschedule(), p.CanReview(), p.CanResubmit(), p.CanEdit(), p.Unconfirmed()}); got != tc.want {
			t.Errorf("%s: %+v, want %+v", name, got, tc.want)
		}
		before := p
		text := "new"
		if err := p.ApplyPatch(PostPatch{Content: &text}, time.Now()); (err == nil) != tc.want.edit || (err != nil && p.Content != before.Content) {
			t.Errorf("%s: edited %v", name, err)
		}
		raw, err := json.Marshal(tc.post)
		if err != nil || strings.Contains(string(raw), "sealed") || strings.Contains(string(raw), `"publication_unconfirmed":true`) != tc.want.unconfirmed {
			t.Errorf("%s: clients see %s %v", name, raw, err)
		}
	}
	if !slices.Contains(ActivePostStatuses(), PostStatusAwaitingPlatform) || !isPlanned(PostStatusAwaitingPlatform) {
		t.Error("a waiting post does not count as one that will be public")
	}
}

// What the last error of a post with an open publication says about it. Two sentences are spelled out here: posts keep
// them, and the studio looks for the first one (lib/schedule.ts), so other words would lose the state of posts that are there.
func TestPublicationStates(t *testing.T) {
	const failed, awaiting = PostStatusFailed, PostStatusAwaitingPlatform
	for name, tc := range map[string]struct {
		status, message string
		handle          bool
		want            PublicationState
		waitedOut       bool // of those a person may give up
	}{
		"silent for a day":           {failed, NotConfirmedMessage, true, PublicationNotConfirmed, true},
		"refused":                    {failed, NotConfirmedBecause("refused (403)"), true, PublicationNotConfirmed, false},
		"asked again":                {PostStatusQueued, NotConfirmedMessage, true, PublicationNotConfirmed, true},
		"being asked":                {PostStatusProcessing, NotPostedMessage, true, PublicationNotPosted, true},
		"not posted by the owner":    {failed, "outcome unknown: not confirmed: the owner of the account has not posted it within 24 hours", true, PublicationNotPosted, true},
		"handed over":                {awaiting, "handed over: the owner of the account has to post it", true, PublicationHandedOver, false},
		"handed over, then a fault":  {failed, HandedOverMessage, true, "", false},
		"the platform is working":    {awaiting, "", true, "", false},
		"cut while it was open":      {failed, RecoveredOpenMessage, true, "", false},
		"given up":                   {failed, NotConfirmedMessage, false, "", false},
		"published after all":        {PostStatusPublished, NotPostedMessage, true, "", false},
		"cancelled":                  {PostStatusCancelled, NotConfirmedMessage, true, "", false},
		"words that begin otherwise": {failed, "refused: " + NotConfirmedMessage, true, "", false},
	} {
		p := Post{Status: tc.status, LastErrorMessage: tc.message}
		if tc.handle {
			p.EncryptedPublishHandle = "sealed"
		}
		giveUp := tc.want == PublicationNotConfirmed || tc.want == PublicationNotPosted
		if got := p.PublicationState(); got != tc.want || p.MayGiveUp() != giveUp || p.WaitedOut() != tc.waitedOut {
			t.Errorf("%s: %q, may be given up %t, waited out %t", name, got, p.MayGiveUp(), p.WaitedOut())
		}
	}
}

func TestRetryDelay(t *testing.T) {
	for attempt, want := range map[int]time.Duration{1: time.Minute, 2: 5 * time.Minute, 3: 15 * time.Minute, 9: 15 * time.Minute} {
		if got := RetryDelay(attempt); got != want {
			t.Errorf("after attempt %d: %s, want %s", attempt, got, want)
		}
	}
}
