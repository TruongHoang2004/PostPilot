package domain

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Page health levels, from best to worst. A report's Status is its worst signal (info does not count).
const (
	HealthOK     = "ok"
	HealthInfo   = "info"
	HealthWarn   = "warn"
	HealthDanger = "danger"
)

// Page health thresholds. Meta publishes none; these are conservative operator defaults.
const (
	HealthHistoryDays  = 14 // published history the report covers
	HealthUpcomingDays = 7  // planned posts the report looks ahead at
	// HealthTrackedAge is how long after publishing a post's engagement and existence keep being checked.
	HealthTrackedAge = HealthHistoryDays * 24 * time.Hour
	// HealthSettledAge: after this age a post's engagement barely changes, so it is re-read at most daily.
	HealthSettledAge = 72 * time.Hour
	HealthMaturedAge = 48 * time.Hour // posts younger than this are left out of engagement averages

	HealthPostsPerDayWarn   = 10
	HealthPostsPerDayDanger = 20
	HealthMinGap            = time.Hour
	HealthRampFactor        = 3  // last 7 days vs the 7 before
	HealthRampMinPosts      = 10 // ramp is only flagged from this many posts a week
	HealthMissingConfirm    = 2  // consecutive "does not exist" answers before a post counts as removed
	HealthEngagementDrop    = 0.5
	HealthEngagementMinPost = 3
	HealthEngagementMinAvg  = 5.0
	HealthFollowerDropPct   = 2.0
	HealthFollowerDropMin   = 10
	HealthSharedAccountMin  = 3 // Pages depending on one platform account before it is flagged

	// ErrorCodeSpamBlock is Meta's "blocked for policy violations / spam" publish error.
	ErrorCodeSpamBlock = 368
)

// PageStatsReader is an optional adapter capability: read a Page's audience and its posts' engagement.
type PageStatsReader interface {
	PageSnapshot(ctx context.Context, req PageStatsRequest) (*PageSnapshot, error)
	// PostEngagement reports Missing (with a nil error) when the platform says the post no longer exists.
	PostEngagement(ctx context.Context, req PostStatsRequest) (*PostEngagement, error)
}

// PageStatsRequest asks for a Page's audience snapshot.
type PageStatsRequest struct {
	Channel     Channel
	AccessToken string
}

// PageSnapshot is a Page's audience at one moment.
type PageSnapshot struct {
	Followers int
	Fans      int
}

// PostStatsRequest asks for one published post's engagement.
type PostStatsRequest struct {
	Channel        Channel
	AccessToken    string
	ExternalPostID string
	MediaType      string
}

// PostEngagement is one read of a published post's public engagement.
type PostEngagement struct {
	Reactions int
	Comments  int
	Shares    int
	Missing   bool
}

// ChannelDailyStat is a Page's audience snapshot for one (UTC) day.
type ChannelDailyStat struct {
	OrganizationID string    `json:"-"`
	ChannelID      string    `json:"channel_id"`
	Date           string    `json:"date"` // YYYY-MM-DD (UTC)
	Followers      int       `json:"followers"`
	Fans           int       `json:"fans"`
	CapturedAt     time.Time `json:"captured_at"`
}

// PostStat is the latest engagement read of a published post.
type PostStat struct {
	PostID         string     `json:"post_id"`
	OrganizationID string     `json:"-"`
	ChannelID      string     `json:"channel_id"`
	Reactions      int        `json:"reactions"`
	Comments       int        `json:"comments"` // excludes the comments PostPilot posted itself
	Shares         int        `json:"shares"`
	MissingChecks  int        `json:"missing_checks"`
	MissingSince   *time.Time `json:"missing_since,omitempty"`
	CheckedAt      time.Time  `json:"checked_at"`
}

// Interactions is the engagement total used for trends.
func (s PostStat) Interactions() int { return s.Reactions + s.Comments + s.Shares }

// ApplyEngagement folds one read into the stat. ownComments (comments PostPilot posted) are subtracted.
// It reports true exactly once: when the post has just been confirmed missing.
func (s *PostStat) ApplyEngagement(e PostEngagement, ownComments int, now time.Time) bool {
	s.CheckedAt = now
	if e.Missing {
		s.MissingChecks++
		if s.MissingSince == nil && s.MissingChecks >= HealthMissingConfirm {
			t := now
			s.MissingSince = &t
			return true
		}
		return false
	}
	s.MissingChecks, s.MissingSince = 0, nil
	s.Reactions, s.Shares = e.Reactions, e.Shares
	s.Comments = max(e.Comments-ownComments, 0)
	return false
}

// NeedsCheck says whether the collector should read the post again now.
func (s PostStat) NeedsCheck(publishedAt, now time.Time) bool {
	if s.MissingSince != nil || now.Sub(publishedAt) > HealthTrackedAge {
		return false
	}
	// An unconfirmed "missing" answer is re-checked on the next run, whatever the post's age.
	if s.CheckedAt.IsZero() || s.MissingChecks > 0 || now.Sub(publishedAt) <= HealthSettledAge {
		return true
	}
	return now.Sub(s.CheckedAt) >= 24*time.Hour
}

// HealthSignal is one finding about a Page.
type HealthSignal struct {
	Level  string `json:"level"`
	Code   string `json:"code"`
	Title  string `json:"title"`
	Detail string `json:"detail"`
}

// HealthDay counts a Page's posts on one local day.
type HealthDay struct {
	Date      string `json:"date"` // YYYY-MM-DD in the report's time zone
	Published int    `json:"published"`
	Failed    int    `json:"failed"`
	Planned   int    `json:"planned"` // scheduled, queued or processing
	Upcoming  bool   `json:"upcoming"`
}

// PostHealth is one published post with its latest engagement.
type PostHealth struct {
	PostID         string     `json:"post_id"`
	Snippet        string     `json:"snippet"`
	MediaType      string     `json:"media_type"`
	ExternalPostID string     `json:"external_post_id"`
	PublishedAt    time.Time  `json:"published_at"`
	Checked        bool       `json:"checked"`
	CheckedAt      *time.Time `json:"checked_at,omitempty"`
	Reactions      int        `json:"reactions"`
	Comments       int        `json:"comments"`
	Shares         int        `json:"shares"`
	Interactions   int        `json:"interactions"`
	Missing        bool       `json:"missing"`
	MissingSince   *time.Time `json:"missing_since,omitempty"`
}

// SharedContent is a post of this Page whose media or text another Page of the workspace also uses that day.
type SharedContent struct {
	PostID           string `json:"post_id"`
	Date             string `json:"date"`
	Reason           string `json:"reason"` // "media" or "text"
	OtherPostID      string `json:"other_post_id"`
	OtherChannelID   string `json:"other_channel_id"`
	OtherChannelName string `json:"other_channel_name"`
}

// FollowerPoint is one day of a Page's audience in the report's time zone.
type FollowerPoint struct {
	Date      string `json:"date"`
	Followers int    `json:"followers"`
	Fans      int    `json:"fans"`
}

// PageHealthInput is everything a report is computed from.
type PageHealthInput struct {
	Channel      Channel
	Posts        []Post            // this Page, history window and upcoming window
	OtherPosts   []Post            // the workspace's other Pages, same windows
	ChannelNames map[string]string // channel id -> name
	Stats        map[string]PostStat
	Daily        []ChannelDailyStat // ascending by date
	// PagesOnAccount counts the active Pages (this one included) connected through the same platform account.
	PagesOnAccount int
	Now            time.Time
	Location       *time.Location
}

// PageHealthReport is the per-Page statistics and health page.
type PageHealthReport struct {
	ChannelID             string          `json:"channel_id"`
	Status                string          `json:"status"`
	GeneratedAt           time.Time       `json:"generated_at"`
	Timezone              string          `json:"timezone"`
	LastCollectedAt       *time.Time      `json:"last_collected_at,omitempty"`
	Signals               []HealthSignal  `json:"signals"`
	Days                  []HealthDay     `json:"days"`
	Published7d           int             `json:"published_7d"`
	PublishedPrev7d       int             `json:"published_prev_7d"`
	AvgPerDay7d           float64         `json:"avg_per_day_7d"`
	MaxPerDay             int             `json:"max_per_day"`
	MaxPerDayDate         string          `json:"max_per_day_date,omitempty"`
	ShortGaps             int             `json:"short_gaps"`
	MinGapMinutes         *int            `json:"min_gap_minutes,omitempty"`
	LastPublishedAt       *time.Time      `json:"last_published_at,omitempty"`
	Followers             []FollowerPoint `json:"followers"`
	FollowersChange7d     *int            `json:"followers_change_7d,omitempty"`
	Posts                 []PostHealth    `json:"posts"`
	AvgInteractions7d     *float64        `json:"avg_interactions_7d,omitempty"`
	AvgInteractionsPrev7d *float64        `json:"avg_interactions_prev_7d,omitempty"`
	RemovedPosts          int             `json:"removed_posts"`
	SpamBlocks            int             `json:"spam_blocks"`
	SharedContent         []SharedContent `json:"shared_content"`
}

func isPlanned(status string) bool {
	return status == PostStatusScheduled || status == PostStatusQueued || status == PostStatusProcessing || status == PostStatusAwaitingPlatform
}

func willGoOut(p Post) bool { return isPlanned(p.Status) || p.WaitingUntil() != nil }

// postTime is when a post went (or will go) out.
func postTime(p Post) time.Time {
	if p.Status == PostStatusPublished && p.PublishedAt != nil {
		return *p.PublishedAt
	}
	if at := p.WaitingUntil(); at != nil {
		return *at
	}
	return p.ScheduledAt
}

// healthSnippet shortens post content for a list row.
func healthSnippet(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 90 {
		return string(r[:89]) + "…"
	}
	if s == "" {
		return "(không có nội dung chữ)"
	}
	return s
}

// shortDate turns YYYY-MM-DD into DD/MM for messages.
func shortDate(iso string) string {
	if t, err := time.Parse("2006-01-02", iso); err == nil {
		return t.Format("02/01")
	}
	return iso
}

// textKey normalizes content for duplicate detection; short texts are not compared.
func textKey(s string) string {
	s = strings.ToLower(strings.Join(strings.Fields(s), " "))
	if len([]rune(s)) < 20 {
		return ""
	}
	return s
}

// EvaluatePageHealth computes a Page's statistics and health signals. It is pure: all data comes in.
func EvaluatePageHealth(in PageHealthInput) PageHealthReport {
	loc := in.Location
	if loc == nil {
		loc = time.UTC
	}
	now := in.Now.UTC()
	day := func(t time.Time) string { return t.In(loc).Format("2006-01-02") }
	r := PageHealthReport{ChannelID: in.Channel.ID, GeneratedAt: now, Timezone: loc.String(),
		Signals: []HealthSignal{}, Followers: []FollowerPoint{}, Posts: []PostHealth{}, SharedContent: []SharedContent{}}
	add := func(level, code, title, detail string) {
		r.Signals = append(r.Signals, HealthSignal{Level: level, Code: code, Title: title, Detail: detail})
	}

	// Day buckets: history, today, upcoming.
	today := time.Date(now.In(loc).Year(), now.In(loc).Month(), now.In(loc).Day(), 0, 0, 0, 0, loc)
	index := map[string]int{}
	for i := -(HealthHistoryDays - 1); i <= HealthUpcomingDays; i++ {
		d := today.AddDate(0, 0, i).Format("2006-01-02")
		index[d] = len(r.Days)
		r.Days = append(r.Days, HealthDay{Date: d, Upcoming: i > 0})
	}
	historyFrom := today.AddDate(0, 0, -(HealthHistoryDays - 1))

	var times []time.Time // published and planned posts in the last and next 7 days, for gaps
	for _, p := range in.Posts {
		t := postTime(p)
		i, ok := index[day(t)]
		if !ok {
			continue
		}
		switch {
		case p.Status == PostStatusPublished:
			r.Days[i].Published++
			if r.LastPublishedAt == nil || t.After(*r.LastPublishedAt) {
				tt := t
				r.LastPublishedAt = &tt
			}
			switch age := now.Sub(t); {
			case age < 7*24*time.Hour:
				r.Published7d++
			case age < 14*24*time.Hour:
				r.PublishedPrev7d++
			}
		case p.Status == PostStatusFailed && p.WaitingUntil() == nil:
			r.Days[i].Failed++
			if p.LastErrorCode == ErrorCodeSpamBlock {
				r.SpamBlocks++
			}
		case willGoOut(p) && !t.Before(now.Add(-time.Hour)):
			r.Days[i].Planned++
		default:
			continue
		}
		if (p.Status == PostStatusPublished || willGoOut(p)) && t.After(now.Add(-7*24*time.Hour)) {
			times = append(times, t)
		}
	}
	r.AvgPerDay7d = float64(r.Published7d) / 7
	for _, d := range r.Days {
		if n := d.Published + d.Planned; n > r.MaxPerDay {
			r.MaxPerDay, r.MaxPerDayDate = n, d.Date
		}
	}
	sort.Slice(times, func(a, b int) bool { return times[a].Before(times[b]) })
	for i := 1; i < len(times); i++ {
		gap := times[i].Sub(times[i-1])
		if gap < HealthMinGap {
			r.ShortGaps++
		}
		if m := int(gap.Minutes()); r.MinGapMinutes == nil || m < *r.MinGapMinutes {
			r.MinGapMinutes = &m
		}
	}

	// Engagement and removed posts.
	var recentSum, prevSum, recentN, prevN int
	for _, p := range in.Posts {
		if p.Status != PostStatusPublished || p.PublishedAt == nil || p.ExternalPostID == "" || p.PublishedAt.Before(historyFrom) {
			continue
		}
		row := PostHealth{PostID: p.ID, Snippet: healthSnippet(p.Content), MediaType: p.MediaType,
			ExternalPostID: p.ExternalPostID, PublishedAt: *p.PublishedAt}
		if st, ok := in.Stats[p.ID]; ok && !st.CheckedAt.IsZero() {
			checked := st.CheckedAt
			row.Checked, row.CheckedAt = true, &checked
			row.Reactions, row.Comments, row.Shares, row.Interactions = st.Reactions, st.Comments, st.Shares, st.Interactions()
			row.Missing, row.MissingSince = st.MissingSince != nil, st.MissingSince
			if r.LastCollectedAt == nil || checked.After(*r.LastCollectedAt) {
				r.LastCollectedAt = &checked
			}
			if row.Missing {
				r.RemovedPosts++
			} else if age := now.Sub(*p.PublishedAt); age >= HealthMaturedAge && age < 7*24*time.Hour {
				recentSum, recentN = recentSum+row.Interactions, recentN+1
			} else if age >= 7*24*time.Hour && age < 14*24*time.Hour {
				prevSum, prevN = prevSum+row.Interactions, prevN+1
			}
		}
		r.Posts = append(r.Posts, row)
	}
	sort.Slice(r.Posts, func(a, b int) bool { return r.Posts[a].PublishedAt.After(r.Posts[b].PublishedAt) })
	if recentN > 0 {
		v := float64(recentSum) / float64(recentN)
		r.AvgInteractions7d = &v
	}
	if prevN > 0 {
		v := float64(prevSum) / float64(prevN)
		r.AvgInteractionsPrev7d = &v
	}

	// Followers: last snapshot of each local day.
	for _, d := range in.Daily {
		if r.LastCollectedAt == nil || d.CapturedAt.After(*r.LastCollectedAt) {
			c := d.CapturedAt
			r.LastCollectedAt = &c
		}
		pt := FollowerPoint{Date: day(d.CapturedAt), Followers: d.Followers, Fans: d.Fans}
		if n := len(r.Followers); n > 0 && r.Followers[n-1].Date == pt.Date {
			r.Followers[n-1] = pt
		} else {
			r.Followers = append(r.Followers, pt)
		}
	}
	if n := len(r.Followers); n > 1 {
		latest := r.Followers[n-1]
		cut, _ := time.ParseInLocation("2006-01-02", latest.Date, loc)
		cut = cut.AddDate(0, 0, -7)
		base := r.Followers[0]
		for _, f := range r.Followers {
			if t, _ := time.ParseInLocation("2006-01-02", f.Date, loc); !t.After(cut) {
				base = f
			}
		}
		if base.Date != latest.Date {
			change := latest.Followers - base.Followers
			r.FollowersChange7d = &change
		}
	}

	// Content shared with other Pages on the same day.
	type key struct{ date, kind, value string }
	others := map[key][]Post{}
	for _, o := range in.OtherPosts {
		if o.ChannelID == in.Channel.ID || !(o.Status == PostStatusPublished || willGoOut(o)) {
			continue
		}
		d := day(postTime(o))
		for _, u := range o.MediaURLs {
			if u != "" {
				others[key{d, "media", u}] = append(others[key{d, "media", u}], o)
			}
		}
		if k := textKey(o.Content); k != "" {
			others[key{d, "text", k}] = append(others[key{d, "text", k}], o)
		}
	}
	seen := map[string]bool{}
	for _, p := range in.Posts {
		if !(p.Status == PostStatusPublished || willGoOut(p)) {
			continue
		}
		d := day(postTime(p))
		if _, inWindow := index[d]; !inWindow {
			continue
		}
		keys := make([]key, 0, len(p.MediaURLs)+1)
		for _, u := range p.MediaURLs {
			if u != "" {
				keys = append(keys, key{d, "media", u})
			}
		}
		if k := textKey(p.Content); k != "" {
			keys = append(keys, key{d, "text", k})
		}
		for _, k := range keys {
			for _, o := range others[k] {
				id := p.ID + "|" + o.ID
				if seen[id] {
					continue
				}
				seen[id] = true
				name := in.ChannelNames[o.ChannelID]
				if name == "" {
					name = o.ChannelName
				}
				r.SharedContent = append(r.SharedContent, SharedContent{PostID: p.ID, Date: d, Reason: k.kind,
					OtherPostID: o.ID, OtherChannelID: o.ChannelID, OtherChannelName: name})
			}
		}
	}
	sort.SliceStable(r.SharedContent, func(a, b int) bool { return r.SharedContent[a].Date > r.SharedContent[b].Date })

	// Signals, worst first.
	if in.Channel.TokenStatus == TokenStatusExpired || in.Channel.TokenStatus == TokenStatusRevoked {
		add(HealthDanger, "token_invalid", "Token Page không còn hợp lệ",
			"PostPilot không đăng được và không đọc được số liệu của Page này. Hãy kết nối lại Facebook.")
	} else if !in.Channel.IsActive {
		add(HealthWarn, "channel_inactive", "Page đang tắt trong PostPilot", "Page sẽ không đăng bài và không được thu thập số liệu.")
	}
	if r.SpamBlocks > 0 {
		add(HealthDanger, "spam_block", fmt.Sprintf("Facebook chặn %d lần đăng bài (lỗi 368)", r.SpamBlocks),
			"Lỗi 368 nghĩa là Facebook tạm chặn Page vì nghi spam hoặc vi phạm chính sách. Dừng đăng tự động vài ngày và xem Trạng thái tài khoản của Page.")
	}
	if r.RemovedPosts > 0 {
		add(HealthDanger, "posts_removed", fmt.Sprintf("%d bài không còn trên Facebook", r.RemovedPosts),
			"Facebook báo bài không tồn tại ở nhiều lần kiểm tra liên tiếp: bài có thể bị gỡ vì vi phạm (bản quyền, spam…) hoặc đã bị xoá thủ công. Xem Trạng thái tài khoản của Page.")
	}
	switch {
	case r.MaxPerDay > HealthPostsPerDayDanger:
		add(HealthDanger, "too_many_per_day", fmt.Sprintf("Đăng quá dày: %d bài ngày %s", r.MaxPerDay, shortDate(r.MaxPerDayDate)),
			fmt.Sprintf("Hơn %d bài một ngày trên một Page rất dễ bị coi là spam. Nên giữ khoảng 3–10 bài mỗi ngày.", HealthPostsPerDayDanger))
	case r.MaxPerDay > HealthPostsPerDayWarn:
		add(HealthWarn, "many_per_day", fmt.Sprintf("Đăng dày: %d bài ngày %s", r.MaxPerDay, shortDate(r.MaxPerDayDate)),
			fmt.Sprintf("Trên %d bài một ngày làm giảm tiếp cận mỗi bài và tăng rủi ro bị coi là spam.", HealthPostsPerDayWarn))
	}
	if r.ShortGaps > 0 {
		add(HealthWarn, "short_gaps", fmt.Sprintf("%d lần hai bài cách nhau dưới %d phút", r.ShortGaps, int(HealthMinGap.Minutes())),
			"Tính cả bài đã đăng và bài đã lên lịch trong 7 ngày trước và sau. Nên giãn mỗi bài cách nhau ít nhất 1–2 giờ.")
	}
	if r.PublishedPrev7d > 0 && r.Published7d >= HealthRampMinPosts && r.Published7d > HealthRampFactor*r.PublishedPrev7d {
		add(HealthWarn, "sudden_ramp", fmt.Sprintf("Tăng tần suất đột ngột: %d bài tuần này, %d bài tuần trước", r.Published7d, r.PublishedPrev7d),
			"Tăng dần trong 2–3 tuần thay vì nhảy vọt. Chỉ tính các bài đăng qua PostPilot.")
	}
	if n := len(r.SharedContent); n > 0 {
		add(HealthWarn, "shared_content", fmt.Sprintf("%d bài trùng ảnh/video hoặc nội dung với Page khác trong cùng ngày", n),
			"Nhiều Page đăng cùng nội dung trong một ngày dễ bị coi là mạng lưới spam. Hãy dùng ảnh và lời viết riêng cho từng Page.")
	}
	if r.AvgInteractions7d != nil && r.AvgInteractionsPrev7d != nil && recentN >= HealthEngagementMinPost && prevN >= HealthEngagementMinPost &&
		*r.AvgInteractionsPrev7d >= HealthEngagementMinAvg && *r.AvgInteractions7d < HealthEngagementDrop**r.AvgInteractionsPrev7d {
		add(HealthWarn, "engagement_drop", fmt.Sprintf("Tương tác giảm mạnh: trung bình %.1f mỗi bài, tuần trước %.1f", *r.AvgInteractions7d, *r.AvgInteractionsPrev7d),
			"Tương tác giảm hơn một nửa có thể là dấu hiệu Page bị giảm phân phối. Xem Trạng thái tài khoản và chất lượng nội dung gần đây.")
	}
	if c := r.FollowersChange7d; c != nil && *c <= -HealthFollowerDropMin && len(r.Followers) > 0 {
		base := r.Followers[len(r.Followers)-1].Followers - *c
		if base > 0 && float64(-*c)*100/float64(base) >= HealthFollowerDropPct {
			add(HealthWarn, "followers_drop", fmt.Sprintf("Mất %d người theo dõi trong 7 ngày", -*c),
				"Lượng người bỏ theo dõi tăng thường do đăng quá nhiều hoặc nội dung không còn phù hợp.")
		}
	}
	if in.PagesOnAccount >= HealthSharedAccountMin {
		who := in.Channel.ConnectedAccountName
		if who == "" {
			who = "một tài khoản"
		}
		add(HealthInfo, "shared_account", fmt.Sprintf("%d Page phụ thuộc vào tài khoản %s", in.PagesOnAccount, who),
			"Nếu tài khoản này bị khoá, PostPilot mất quyền vào tất cả các Page đó cùng lúc. Hãy thêm quản trị viên dự phòng hoặc quản lý Page qua Meta Business Portfolio.")
	}
	if r.LastCollectedAt == nil {
		add(HealthInfo, "no_data", "Chưa có số liệu từ Facebook",
			"PostPilot thu thập số liệu định kỳ vài giờ một lần. Bấm \"Cập nhật số liệu\" để lấy ngay.")
	}

	r.Status = HealthOK
	for _, s := range r.Signals {
		if s.Level == HealthDanger {
			r.Status = HealthDanger
			break
		}
		if s.Level == HealthWarn {
			r.Status = HealthWarn
		}
	}
	return r
}
