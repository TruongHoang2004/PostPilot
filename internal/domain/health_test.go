package domain

import (
	"fmt"
	"testing"
	"time"
)

var healthNow = time.Date(2026, 12, 23, 5, 0, 0, 0, time.UTC) // 12:00 in Ho Chi Minh City

func hcm(t *testing.T) *time.Location {
	loc, err := time.LoadLocation("Asia/Ho_Chi_Minh")
	if err != nil {
		t.Skip("tzdata unavailable")
	}
	return loc
}

func published(id, channel string, at time.Time, media ...string) Post {
	t := at
	return Post{ID: id, ChannelID: channel, Status: PostStatusPublished, ScheduledAt: at, PublishedAt: &t,
		ExternalPostID: "ext_" + id, Content: "nội dung riêng của bài " + id, MediaURLs: media}
}

func codes(r PageHealthReport) map[string]string {
	out := map[string]string{}
	for _, s := range r.Signals {
		out[s.Code] = s.Level
	}
	return out
}

func activePage() Channel {
	return Channel{ID: "ch1", Name: "Page A", IsActive: true, TokenStatus: TokenStatusActive, ConnectedAccountName: "Bảo An"}
}

func TestHealthyPageHasNoWarnings(t *testing.T) {
	var posts []Post
	stats := map[string]PostStat{}
	for i := range 10 { // one post a day, three hours apart from anything else
		p := published(fmt.Sprintf("p%d", i), "ch1", healthNow.Add(-time.Duration(i)*24*time.Hour-3*time.Hour))
		posts = append(posts, p)
		stats[p.ID] = PostStat{PostID: p.ID, Reactions: 10, CheckedAt: healthNow}
	}
	r := EvaluatePageHealth(PageHealthInput{Channel: activePage(), Posts: posts, Stats: stats, Now: healthNow, Location: hcm(t), PagesOnAccount: 1})
	if r.Status != HealthOK || len(r.Signals) != 0 {
		t.Fatalf("status %s signals %+v", r.Status, r.Signals)
	}
	if len(r.Days) != HealthHistoryDays+HealthUpcomingDays || r.Published7d != 7 || r.MaxPerDay != 1 {
		t.Fatalf("days=%d published7d=%d max=%d", len(r.Days), r.Published7d, r.MaxPerDay)
	}
	if r.LastCollectedAt == nil || len(r.Posts) != 10 || !r.Posts[0].PublishedAt.After(r.Posts[1].PublishedAt) {
		t.Fatalf("posts must be listed newest first with collection time: %+v", r.Posts)
	}
}

func TestBurstOfScheduledPostsIsFlaggedBeforeTheyGoOut(t *testing.T) {
	loc := hcm(t)
	tomorrow := time.Date(2026, 12, 24, 8, 0, 0, 0, loc)
	var posts []Post
	for i := range 22 { // 22 posts tomorrow, 20 minutes apart
		posts = append(posts, Post{ID: fmt.Sprintf("s%d", i), ChannelID: "ch1", Status: PostStatusScheduled,
			ScheduledAt: tomorrow.Add(time.Duration(i) * 20 * time.Minute)})
	}
	r := EvaluatePageHealth(PageHealthInput{Channel: activePage(), Posts: posts, Now: healthNow, Location: loc})
	c := codes(r)
	if c["too_many_per_day"] != HealthDanger || c["short_gaps"] != HealthWarn || r.Status != HealthDanger {
		t.Fatalf("signals %+v", r.Signals)
	}
	if r.MaxPerDayDate != "2026-12-24" || r.ShortGaps != 21 || r.MinGapMinutes == nil || *r.MinGapMinutes != 20 {
		t.Fatalf("max=%d on %s gaps=%d min=%v", r.MaxPerDay, r.MaxPerDayDate, r.ShortGaps, r.MinGapMinutes)
	}
	if d := r.Days[HealthHistoryDays]; d.Date != "2026-12-24" || d.Planned != 22 || !d.Upcoming {
		t.Fatalf("tomorrow bucket %+v", d)
	}
}

func TestSameMediaOrTextOnAnotherPageTheSameDayIsFlagged(t *testing.T) {
	at := healthNow.Add(-2 * time.Hour)
	own := []Post{published("a", "ch1", at, "https://cdn/x.jpg"), published("b", "ch1", at.Add(-26*time.Hour), "https://cdn/y.jpg")}
	text := published("c", "ch1", at.Add(-3*time.Hour))
	text.Content = "Cây lựu đỏ Ấn Độ giống chuẩn, giao toàn quốc"
	own = append(own, text)
	sameText := published("o3", "ch3", at.Add(-time.Hour))
	sameText.Content = "  cây lựu đỏ ấn độ giống chuẩn,   giao toàn quốc "
	others := []Post{
		published("o1", "ch2", at.Add(5*time.Minute), "https://cdn/x.jpg"),   // same image, same day
		published("o2", "ch2", at.Add(-5*24*time.Hour), "https://cdn/y.jpg"), // same image, other day
		sameText, // same text, same day
		{ID: "o4", ChannelID: "ch2", Status: PostStatusCancelled, ScheduledAt: at, MediaURLs: []string{"https://cdn/x.jpg"}},
	}
	r := EvaluatePageHealth(PageHealthInput{Channel: activePage(), Posts: own, OtherPosts: others,
		ChannelNames: map[string]string{"ch2": "Page B", "ch3": "Page C"}, Now: healthNow, Location: hcm(t)})
	if codes(r)["shared_content"] != HealthWarn || len(r.SharedContent) != 2 {
		t.Fatalf("shared %+v", r.SharedContent)
	}
	got := map[string]string{}
	for _, s := range r.SharedContent {
		got[s.PostID] = s.Reason + ":" + s.OtherChannelName
	}
	if got["a"] != "media:Page B" || got["c"] != "text:Page C" {
		t.Fatalf("shared %+v", r.SharedContent)
	}
}

func TestRemovedPostsSpamBlocksAndExpiredTokenAreDanger(t *testing.T) {
	gone := published("g", "ch1", healthNow.Add(-3*24*time.Hour))
	since := healthNow.Add(-time.Hour)
	blocked := Post{ID: "f", ChannelID: "ch1", Status: PostStatusFailed, ScheduledAt: healthNow.Add(-time.Hour), LastErrorCode: ErrorCodeSpamBlock}
	ch := activePage()
	ch.TokenStatus = TokenStatusExpired
	r := EvaluatePageHealth(PageHealthInput{Channel: ch, Posts: []Post{gone, blocked},
		Stats: map[string]PostStat{"g": {PostID: "g", CheckedAt: since, MissingChecks: 2, MissingSince: &since}}, Now: healthNow, Location: hcm(t)})
	c := codes(r)
	if c["posts_removed"] != HealthDanger || c["spam_block"] != HealthDanger || c["token_invalid"] != HealthDanger || r.Status != HealthDanger {
		t.Fatalf("signals %+v", r.Signals)
	}
	if r.RemovedPosts != 1 || r.SpamBlocks != 1 || !r.Posts[0].Missing {
		t.Fatalf("removed=%d blocks=%d posts=%+v", r.RemovedPosts, r.SpamBlocks, r.Posts)
	}
}

func TestEngagementDropRampFollowersAndSharedAccount(t *testing.T) {
	var posts []Post
	stats := map[string]PostStat{}
	for i := range 3 { // previous week: 3 posts with 40 interactions each
		p := published(fmt.Sprintf("old%d", i), "ch1", healthNow.Add(-time.Duration(8+i)*24*time.Hour))
		posts, stats[p.ID] = append(posts, p), PostStat{PostID: p.ID, Reactions: 40, CheckedAt: healthNow}
	}
	for i := range 12 { // this week: 12 posts, 5 interactions each (all older than 48h except the last two)
		p := published(fmt.Sprintf("new%d", i), "ch1", healthNow.Add(-time.Duration(12+i*10)*time.Hour))
		posts, stats[p.ID] = append(posts, p), PostStat{PostID: p.ID, Reactions: 5, CheckedAt: healthNow}
	}
	daily := []ChannelDailyStat{
		{Date: "2026-12-15", Followers: 1000, CapturedAt: time.Date(2026, 12, 15, 3, 0, 0, 0, time.UTC)},
		{Date: "2026-12-16", Followers: 990, CapturedAt: time.Date(2026, 12, 16, 3, 0, 0, 0, time.UTC)},
		{Date: "2026-12-23", Followers: 960, CapturedAt: time.Date(2026, 12, 23, 3, 0, 0, 0, time.UTC)},
	}
	r := EvaluatePageHealth(PageHealthInput{Channel: activePage(), Posts: posts, Stats: stats, Daily: daily,
		PagesOnAccount: 9, Now: healthNow, Location: hcm(t)})
	c := codes(r)
	if c["engagement_drop"] != HealthWarn || c["sudden_ramp"] != HealthWarn || c["followers_drop"] != HealthWarn || c["shared_account"] != HealthInfo {
		t.Fatalf("signals %+v", r.Signals)
	}
	if r.FollowersChange7d == nil || *r.FollowersChange7d != -30 || len(r.Followers) != 3 {
		t.Fatalf("followers %+v change %v", r.Followers, r.FollowersChange7d)
	}
	if r.Published7d != 12 || r.PublishedPrev7d != 3 {
		t.Fatalf("published %d / %d", r.Published7d, r.PublishedPrev7d)
	}
}

func TestPostStatConfirmsMissingAfterTwoChecksAndRecovers(t *testing.T) {
	var s PostStat
	if s.ApplyEngagement(PostEngagement{Reactions: 4, Comments: 3}, 1, healthNow) || s.Comments != 2 || s.Reactions != 4 {
		t.Fatalf("%+v", s)
	}
	if s.ApplyEngagement(PostEngagement{Missing: true}, 0, healthNow) || s.MissingSince != nil {
		t.Fatalf("one missing answer must not confirm: %+v", s)
	}
	if !s.ApplyEngagement(PostEngagement{Missing: true}, 0, healthNow) || s.MissingSince == nil || s.Reactions != 4 {
		t.Fatalf("second missing answer must confirm and keep the last counts: %+v", s)
	}
	if s.ApplyEngagement(PostEngagement{Missing: true}, 0, healthNow) {
		t.Fatal("confirmation must be reported once")
	}
	if s.ApplyEngagement(PostEngagement{Reactions: 1}, 0, healthNow) || s.MissingSince != nil || s.MissingChecks != 0 {
		t.Fatalf("a post that is back must be cleared: %+v", s)
	}
}

func TestPostStatNeedsCheck(t *testing.T) {
	pub := healthNow.Add(-5 * 24 * time.Hour)
	if !(PostStat{}).NeedsCheck(pub, healthNow) {
		t.Fatal("never checked")
	}
	if (PostStat{CheckedAt: healthNow.Add(-time.Hour)}).NeedsCheck(pub, healthNow) {
		t.Fatal("settled post checked an hour ago")
	}
	if !(PostStat{CheckedAt: healthNow.Add(-time.Hour), MissingChecks: 1}).NeedsCheck(pub, healthNow) {
		t.Fatal("unconfirmed missing post must be re-checked")
	}
	if !(PostStat{CheckedAt: healthNow.Add(-time.Hour)}).NeedsCheck(healthNow.Add(-5*time.Hour), healthNow) {
		t.Fatal("young post must be re-checked every run")
	}
	if (PostStat{}).NeedsCheck(healthNow.Add(-20*24*time.Hour), healthNow) {
		t.Fatal("post past the tracked age")
	}
}
