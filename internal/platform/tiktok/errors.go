package tiktok

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// apiError is a refusal by TikTok, a missing answer, or a post TikTok would not take.
type apiError struct {
	call   string // what was asked for
	detail string // status and TikTok's word for it, or why there was no answer
	text   string // for operators
	status int    // 0: no answer
	retry  bool
	token  bool
	taken  bool // TikTok may have taken the video all the same
	limit  domain.Limit
}

func (e *apiError) Error() string        { return "tiktok: " + e.call + ": " + e.detail }
func (e *apiError) OperatorText() string { return e.text }
func (e *apiError) ErrorCode() int       { return e.status }
func (e *apiError) Subcode() int         { return 0 }
func (e *apiError) IsRetryable() bool    { return e.retry }
func (e *apiError) IsTokenInvalid() bool { return e.token }
func (e *apiError) IsRateLimited() bool  { return e.limit.Wait > 0 }

// Is lets a person look when TikTok may have taken the video.
func (e *apiError) Is(target error) bool { return e.taken && target == domain.ErrOutcomeUnknown }

// PublisherLimit implements domain.LimitedError.
func (e *apiError) PublisherLimit() (domain.Limit, bool) { return e.limit, e.limit.Wait > 0 }

const (
	textRefused     = "TikTok từ chối video"
	textDown        = "TikTok đang lỗi"
	textNoAnswer    = "TikTok không trả lời"
	textUnclear     = "TikTok không trả lời rõ ràng"
	textAccess      = "TikTok từ chối quyền truy cập của Tài khoản"
	textPermissions = "Tài khoản thiếu quyền, cần kết nối lại TikTok"
	textBanned      = "TikTok đang cấm tài khoản đăng bài"
	textPosts       = "tài khoản đã đạt giới hạn đăng của TikTok hôm nay"
)

// TikTok does not say how long its limits last. It counts calls by the minute, and videos and accounts by the day.
const (
	shortWait = time.Minute
	longWait  = time.Hour
)

type refusal struct {
	status int // that TikTok's documentation gives for the word
	text   string
	token  bool
	wait   time.Duration // it is a limit of the account
}

// refusals are the words with which TikTok refuses a call. After any other one, the call may have been carried out.
var refusals = map[string]refusal{
	"access_token_invalid":               {status: 401, text: textAccess, token: true},
	"scope_not_authorized":               {status: 401, text: textPermissions},
	"scope_permission_missed":            {status: 400, text: textPermissions},
	"invalid_param":                      {status: 400, text: textRefused},
	"invalid_params":                     {status: 400, text: textRefused},
	"url_ownership_unverified":           {status: 403, text: "TikTok chưa xác minh tên miền chứa video của PostPilot"},
	"spam_risk_user_banned_from_posting": {status: 403, text: textBanned},
	"spam_risk_too_many_pending_share":   {status: 403, text: "đã có 5 video chờ đăng trong app TikTok", wait: longWait},
	"spam_risk_too_many_posts":           {status: 403, text: textPosts, wait: longWait},
	"reached_active_user_cap":            {status: 403, text: "PostPilot đã đạt số tài khoản được đăng lên TikTok trong ngày", wait: longWait},
	"rate_limit_exceeded":                {status: 429, text: "TikTok đang nhận quá nhiều yêu cầu", wait: shortWait},
}

// refused reads an answer that is not the wanted one. TikTok's word decides, because a refusal can come with HTTP 200.
// Trouble at TikTok is no refusal, whatever word comes with it.
func refused(call string, got reply) *apiError {
	r, known := refusals[got.word]
	if known = known && got.Status < 500; !known {
		r = refusal{status: http.StatusInternalServerError, text: textUnclear}
		if got.Status >= 500 {
			r.text = textDown
		}
	}
	e := &apiError{call: call, detail: strings.TrimSpace(fmt.Sprintf("HTTP %d %s", got.Status, got.word)), text: r.text,
		status: got.Status, token: r.token, retry: !known, taken: !known}
	if e.status < 400 {
		e.status = r.status
	}
	if r.wait > 0 {
		e.limit = domain.Limit{Scope: domain.LimitChannel, Wait: r.wait}
	}
	return e
}

// silence is an error for a call TikTok did not answer.
func silence(call string, err error) *apiError {
	return &apiError{call: call, detail: err.Error(), text: textNoAnswer, retry: true, taken: !domain.IsNothingPublic(err)}
}

// unreadable is an error for a call that has worked, and whose answer lacks what it was made for.
func unreadable(call string, got reply) *apiError {
	return &apiError{call: call, detail: fmt.Sprintf("HTTP %d without the wanted answer", got.Status), text: textUnclear, status: http.StatusInternalServerError, retry: true, taken: true}
}

// asking makes an error of a question out of e. A question starts nothing, and is worth asking again: unless TikTok does
// not know the publication, which only a person can judge.
func asking(e *apiError, word string) *apiError {
	forgotten := word == "invalid_publish_id" || word == "token_not_authorized_for_specified_publish_id"
	e.taken, e.retry = forgotten, !forgotten && !e.token
	return e
}

// failure is why TikTok gave up a video it had taken.
type failure struct {
	text  string
	retry bool
	wait  time.Duration
}

var failures = map[string]failure{
	"auth_removed":                       {text: "tài khoản đã gỡ quyền của PostPilot"},
	"duration_check_failed":              {text: "TikTok không nhận độ dài video"},
	"file_format_check_failed":           {text: "TikTok không nhận định dạng video"},
	"frame_rate_check_failed":            {text: "TikTok không nhận tốc độ khung hình của video"},
	"picture_size_check_failed":          {text: "TikTok không nhận kích thước khung hình của video"},
	"internal":                           {text: "TikTok gặp lỗi khi xử lý video", retry: true},
	"video_pull_failed":                  {text: "TikTok không tải được video từ PostPilot", retry: true},
	"publish_cancelled":                  {text: "đã huỷ trong app TikTok"},
	"spam_risk":                          {text: "TikTok nghi bài là spam"},
	"spam_risk_text":                     {text: "TikTok nghi bài là spam"},
	"spam_risk_user_banned_from_posting": {text: textBanned},
	"spam_risk_too_many_posts":           {text: textPosts, wait: longWait},
}

func failed(call, reason string) *apiError {
	f, ok := failures[reason]
	if !ok {
		f.text = textRefused
	}
	e := &apiError{call: call, detail: strings.TrimSpace("FAILED " + reason), text: f.text, retry: f.retry}
	if f.wait > 0 {
		e.limit = domain.Limit{Scope: domain.LimitChannel, Wait: f.wait}
	}
	return e
}

// wordForm is what TikTok's words look like. Anything else is not repeated.
var wordForm = regexp.MustCompile(`^[A-Za-z_]{1,64}$`)

func wordOf(text string) string {
	if wordForm.MatchString(text) {
		return text
	}
	return ""
}

func asAPIError(err error) (*apiError, bool) {
	return errors.AsType[*apiError](err)
}
