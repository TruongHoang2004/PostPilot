package youtube

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/platform/rest"
)

// apiError is a refusal by YouTube, a missing answer, or a post YouTube would not take.
type apiError struct {
	call   string // what was asked for
	detail string // status and reason, or why there was no answer
	reason string // Google's word for it, if it gave one
	text   string // for operators
	status int    // 0: no answer
	retry  bool
	token  bool
	public bool // the video may be public all the same
	limit  domain.Limit
	after  time.Duration // YouTube asks to wait this long
}

func (e *apiError) Error() string        { return "youtube: " + e.call + ": " + e.detail }
func (e *apiError) OperatorText() string { return e.text }

// ErrorCode is the HTTP status of a refusal. An answer below 400 is none.
func (e *apiError) ErrorCode() int {
	if e.status < 400 {
		return 0
	}
	return e.status
}
func (e *apiError) Subcode() int         { return 0 }
func (e *apiError) IsRetryable() bool    { return e.retry }
func (e *apiError) IsTokenInvalid() bool { return e.token }
func (e *apiError) IsRateLimited() bool  { return e.limit.Wait > 0 }

// Is lets a person look when the video may be public.
func (e *apiError) Is(target error) bool { return e.public && target == domain.ErrOutcomeUnknown }

// PublisherLimit implements domain.LimitedError.
func (e *apiError) PublisherLimit() (domain.Limit, bool) { return e.limit, e.limit.Wait > 0 }

const (
	textRefused     = "YouTube từ chối video"
	textDown        = "YouTube đang lỗi"
	textNoAnswer    = "YouTube không trả lời"
	textUnclear     = "YouTube không trả lời rõ ràng"
	textBusy        = "YouTube đang nhận quá nhiều yêu cầu"
	textQuotaUsed   = "PostPilot đã dùng hết lượt tải lên YouTube hôm nay"
	textAccess      = "YouTube từ chối quyền truy cập của Kênh"
	textChannelFull = "kênh đã đạt giới hạn tải lên của YouTube"
	textPermissions = "Kênh thiếu quyền, cần kết nối lại YouTube"
)

// refusalTexts are the reasons YouTube gives for refusing a call for good. The others are a limit, temporary, or cannot
// be explained better than by their word.
var refusalTexts = map[string]string{
	// These are about the video: nothing will come of its upload.
	"invalidTitle":         "YouTube không nhận tiêu đề",
	"invalidDescription":   "YouTube không nhận phần mô tả",
	"invalidVideoMetadata": "YouTube không nhận thông tin của video",
	"uploadTooLarge":       "video quá lớn với YouTube",

	"youtubeSignupRequired":   "tài khoản Google này chưa có kênh YouTube",
	"forbidden":               textPermissions,
	"insufficientPermissions": textPermissions,
	"accessNotConfigured":     "ứng dụng Google của PostPilot chưa bật YouTube Data API",
}

func (e *apiError) aboutTheVideo() bool {
	return e.reason == "uploadTooLarge" || strings.HasPrefix(e.reason, "invalid") && refusalTexts[e.reason] != ""
}

// The waits YouTube does not tell.
const (
	uploadLimitWait = 4 * time.Hour    // of a channel that has uploaded too much today
	shortWait       = time.Minute      // too many calls at once
	longestForAll   = 10 * time.Minute // what one answer may cost the other workspaces, unless the quota is used up
)

// refusal reads an answer that is not the wanted one. The reason tells more than the status: a Google account without a
// channel and an expired token are both a 401.
func (a *Adapter) refusal(call string, answer rest.Answer) *apiError {
	reason := reasonOf(answer.Body)
	e := &apiError{call: call, reason: reason, detail: strings.TrimSpace(fmt.Sprintf("HTTP %d %s", answer.Status, reason)), status: answer.Status,
		text: textRefused, after: retryAfter(answer.Header, a.now())}
	switch {
	case refusalTexts[reason] != "":
		e.text = refusalTexts[reason]
	case reason == "quotaExceeded", reason == "dailyLimitExceeded":
		_, midnight := quotaDay(a.now())
		e.limit, e.text = domain.Limit{Scope: domain.LimitPlatform, Wait: midnight.Sub(a.now()) + time.Minute}, textQuotaUsed
	case reason == "uploadLimitExceeded":
		e.limit, e.text = domain.Limit{Scope: domain.LimitChannel, Wait: uploadLimitWait}, textChannelFull
	case reason == "rateLimitExceeded":
		e.limit, e.text = domain.Limit{Scope: domain.LimitPlatform, Wait: min(max(e.after, shortWait), longestForAll)}, textBusy
	case reason == "userRateLimitExceeded", answer.Status == http.StatusTooManyRequests:
		e.limit, e.text = domain.Limit{Scope: domain.LimitChannel, Wait: max(e.after, shortWait)}, textBusy
	case answer.Status == http.StatusUnauthorized:
		e.token, e.text = true, textAccess
	case answer.Status >= 500, answer.Status == http.StatusRequestTimeout:
		e.retry, e.text = true, textDown
	case answer.Status < 400: // neither what was asked for nor a refusal
		e.retry, e.text = true, textUnclear
	}
	return e
}

// silence is an error for a call YouTube did not answer.
func silence(call string, err error) *apiError {
	return &apiError{call: call, detail: err.Error(), text: textNoAnswer, retry: true}
}

// unreadable is an error for a file that PostPilot's own storage does not deliver.
func unreadable(detail string) *apiError {
	return &apiError{call: "read the file", detail: detail, text: "chưa đọc được tệp của bài", retry: true}
}

func unclear(call string, status int, detail string) *apiError {
	return &apiError{call: call, detail: detail, status: status, text: textUnclear, retry: true}
}

// word is what Google's reasons look like. Anything else is not repeated.
var word = regexp.MustCompile(`^[A-Za-z]{1,60}$`)

func reasonOf(body []byte) string {
	var answer struct {
		Error struct {
			Errors []struct {
				Reason string `json:"reason"`
			} `json:"errors"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &answer) != nil {
		return ""
	}
	for _, e := range answer.Error.Errors {
		if word.MatchString(e.Reason) {
			return e.Reason
		}
	}
	return ""
}

// retryAfter reads the header of the same name: seconds or a date. 0: YouTube says nothing.
func retryAfter(header http.Header, now time.Time) time.Duration {
	value := header.Get("Retry-After")
	if seconds, err := strconv.Atoi(value); err == nil {
		return time.Duration(min(max(seconds, 0), 7*24*60*60)) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil {
		return max(at.Sub(now), 0)
	}
	return 0
}

func asAPIError(err error) (*apiError, bool) {
	var e *apiError
	return e, errors.As(err, &e)
}
