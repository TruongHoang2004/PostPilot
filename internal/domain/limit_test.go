package domain

import (
	"encoding/json"
	"testing"
	"time"
)

func TestRateLimitKey(t *testing.T) {
	for want, c := range map[string]Channel{
		"321":         {Platform: PlatformFacebook, ExternalID: "321"},
		"654":         {ExternalID: "654"}, // from before platforms existed
		"TIKTOK:321":  {Platform: PlatformTikTok, ExternalID: "321"},
		"TWITTER:321": {Platform: PlatformTwitter, ExternalID: "321"},
	} {
		if got := c.RateLimitKey(); got != want {
			t.Errorf("%s %s: %q, want %q", c.Platform, c.ExternalID, got, want)
		}
	}
}

// A post that waits for its platform is planned, not failed, wherever it is shown or counted.
func TestWaitingPost(t *testing.T) {
	next := healthNow.Add(5 * time.Hour)
	for name, tc := range map[string]struct {
		post  Post
		waits bool
	}{
		"waits":                       {Post{Status: PostStatusFailed, LastErrorCode: ErrorCodeLimited, NextRetryAt: &next}, true},
		"tried again after an error":  {Post{Status: PostStatusFailed, LastErrorCode: 2, NextRetryAt: &next}, false},
		"waited for too long":         {Post{Status: PostStatusFailed, LastErrorCode: ErrorCodeLimited}, false},
		"has waited, now on its way":  {Post{Status: PostStatusQueued, LastErrorCode: ErrorCodeLimited, NextRetryAt: &next}, false},
		"has waited, now rescheduled": {Post{Status: PostStatusScheduled, NextRetryAt: &next}, false},
	} {
		t.Run(name, func(t *testing.T) {
			post := tc.post
			post.ID, post.ChannelID, post.ScheduledAt = "p", "ch1", healthNow.Add(-2*time.Hour)
			raw, err := json.Marshal(&post)
			if err != nil {
				t.Fatal(err)
			}
			var shown map[string]any
			if err := json.Unmarshal(raw, &shown); err != nil {
				t.Fatal(err)
			}
			if until, ok := shown["waiting_until"]; ok != tc.waits || ok && until != next.Format(time.RFC3339) {
				t.Errorf("shown as %s", raw)
			}
			if post.Status != PostStatusFailed {
				return
			}
			post.MediaURLs = []string{"https://cdn.example/a.jpg"}
			soonAfter := Post{ID: "soon after", ChannelID: "ch1", Status: PostStatusScheduled, ScheduledAt: next.Add(10 * time.Minute)}
			theirs := Post{ID: "of another page", ChannelID: "ch2", Status: PostStatusScheduled, ScheduledAt: next.Add(time.Hour), MediaURLs: post.MediaURLs}
			near := EvaluatePageHealth(PageHealthInput{Channel: activePage(), Posts: []Post{post, soonAfter}, OtherPosts: []Post{theirs}, Now: healthNow, Location: hcm(t)})
			if (near.ShortGaps == 1) != tc.waits || (len(near.SharedContent) == 1) != tc.waits {
				t.Errorf("%d short gaps, shared %+v", near.ShortGaps, near.SharedContent)
			}
			post.ChannelID, theirs.ChannelID = "ch2", "ch1"
			if other := EvaluatePageHealth(PageHealthInput{Channel: activePage(), Posts: []Post{theirs}, OtherPosts: []Post{post}, Now: healthNow, Location: hcm(t)}); (len(other.SharedContent) == 1) != tc.waits {
				t.Errorf("shared with the post of another page: %+v", other.SharedContent)
			}
			post.ChannelID = "ch1"
			report := EvaluatePageHealth(PageHealthInput{Channel: activePage(), Posts: []Post{post}, Now: healthNow, Location: hcm(t), PagesOnAccount: 1})
			var planned, failed int
			for _, day := range report.Days {
				planned, failed = planned+day.Planned, failed+day.Failed
			}
			if tc.waits != (planned == 1) || tc.waits == (failed == 1) {
				t.Errorf("counted %d planned, %d failed", planned, failed)
			}
		})
	}
}
