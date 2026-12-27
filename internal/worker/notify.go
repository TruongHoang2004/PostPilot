package worker

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/TruongHoang2004/PostPilot/internal/app/credentials"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/infra/notifier"
)

// Notifications are read at a glance on a phone: the result, the Page, and for a failure the stage and the
// reason. Everything else is one tap away behind the button.

const openPostLabel = "Mở trong PostPilot"

// studioLink opens one post (key "post") or one Page's health (key "page") in the studio, in the right workspace.
func studioLink(frontendURL, orgID, key, id string) string {
	if frontendURL == "" {
		return ""
	}
	q := url.Values{key: {id}}
	if orgID != "" {
		q.Set("org", orgID)
	}
	return frontendURL + "/?" + q.Encode()
}

// commentFailure is one automatic comment that could not be posted.
type commentFailure struct {
	position int
	err      error
}

// notifyPublished reports a post that went live, with the outcome of its comments in the same message.
func (p *Processor) notifyPublished(ctx context.Context, post *domain.Post, channel domain.Channel, publisher domain.PublisherPort, outcome *domain.PublishResult, posted int, failures []commentFailure) {
	desc := publisher.Describe()
	icon := "✅"
	if len(failures) > 0 {
		icon = "⚠️"
	}
	lines := []string{icon + " Đã đăng · " + channel.Name}
	// The public link comes from the adapter: a platform without one gets no link line.
	if linker, ok := publisher.(domain.Permalinker); ok && outcome.ExternalPostID != "" {
		if link := linker.PermalinkURL(channel, outcome.ExternalPostID); link != "" {
			lines = append(lines, link)
		}
	}
	if outcome.Remark != "" {
		lines = append(lines, outcome.Remark)
	}
	if total := posted + len(failures); total > 0 {
		lines = append(lines, fmt.Sprintf("Bình luận: %d/%d", posted, total))
	}
	for _, f := range failures {
		if f.position == 0 {
			lines = append(lines, "Lỗi tải danh sách bình luận: "+failureReason(desc, f.err))
			continue
		}
		lines = append(lines, fmt.Sprintf("Lỗi bình luận %d: %s", f.position, failureReason(desc, f.err)))
	}
	p.notifyPost(ctx, post, lines)
}

// notifyFailed reports a post that will not be tried again.
func (p *Processor) notifyFailed(ctx context.Context, post *domain.Post, channel domain.Channel, stage string, attempt int, err error) {
	desc := p.wording(channel)
	if stage == stageConnection {
		stage += " " + desc.AccountNoun
	}
	lines := []string{"❌ Đăng lỗi · " + channel.Name, "Khâu: " + stage, "Lý do: " + failureReason(desc, err)}
	if attempt > 1 {
		lines = append(lines, fmt.Sprintf("Đã thử %d lần", attempt))
	}
	p.notifyPost(ctx, post, lines)
}

// notifyUnknown reports a post that may be public. reason is nil when the platform did not answer clearly.
func (p *Processor) notifyUnknown(ctx context.Context, post *domain.Post, channel domain.Channel, reason error) {
	desc := p.wording(channel)
	if errors.Is(reason, errNotPosted) { // PostPilot knows where it is
		p.notifyPost(ctx, post, []string{"⚠️ Chưa đăng trong app " + desc.DisplayName + " · " + channel.Name, "Lý do: video nằm trong hộp thư " + desc.DisplayName + " hơn 24 giờ"})
		return
	}
	why := desc.DisplayName + " không trả lời rõ ràng"
	switch {
	case reason == nil:
	case errors.Is(reason, errNotConfirmed):
		why = desc.DisplayName + " chưa xác nhận sau 24 giờ"
	case errors.Is(reason, errQueuedTooLong):
		why = "kẹt hơn 24 giờ sau lần đăng trước"
	default:
		why = failureReason(desc, reason)
	}
	p.notifyPost(ctx, post, []string{"⚠️ Chưa rõ đã đăng hay chưa · " + channel.Name, "Lý do: " + why, "Kiểm tra " + desc.AccountNoun + " trước khi đăng lại"})
}

// notifyHandedOver tells the owner of the account that it is their turn. exchanged: what they find there may not be what
// was approved.
func (p *Processor) notifyHandedOver(ctx context.Context, post *domain.Post, channel domain.Channel, exchanged bool) error {
	desc := p.wording(channel)
	lines := []string{"📥 Đã gửi vào hộp thư " + desc.DisplayName + " · " + channel.Name, "Mở thông báo trong app " + desc.DisplayName + " để đăng"}
	if exchanged {
		lines = append(lines, "⚠️ Tệp bị thay sau khi duyệt, xem lại video trước khi đăng")
	}
	return p.notifyPost(ctx, post, lines)
}

// accountChanged says why a channel lost its connection although its token works.
func accountChanged(desc domain.PlatformDescriptor) string {
	return "tài khoản đang dùng một " + desc.AccountNoun + " khác"
}

// notifyDisconnected reports a channel that has to be connected again.
func (p *Processor) notifyDisconnected(ctx context.Context, channel domain.Channel) {
	ctx, cancel := p.outliving(ctx)
	defer cancel()
	_ = p.notifier.Send(ctx, disconnectedMessage(p.cfg.FrontendURL, channel, p.wording(channel), nil))
}

func disconnectedMessage(frontendURL string, channel domain.Channel, desc domain.PlatformDescriptor, reason error) notifier.Message {
	why := ""
	if errors.Is(reason, credentials.ErrAccountChanged) {
		why = "\nLý do: " + accountChanged(desc)
	}
	return notifier.Message{
		Text:       "❌ " + desc.AccountNoun + " mất kết nối · " + channel.Name + connectionNote(channel) + why + "\nCần kết nối lại " + desc.DisplayName,
		ButtonText: openPostLabel, ButtonURL: studioLink(frontendURL, channel.OrganizationID, "page", channel.ID),
	}
}

func (p *Processor) notifyPost(ctx context.Context, post *domain.Post, lines []string) error {
	return p.notifier.Send(ctx, notifier.Message{
		Text: strings.Join(lines, "\n"), ButtonText: openPostLabel,
		ButtonURL: studioLink(p.cfg.FrontendURL, post.OrganizationID, "post", post.ID),
	})
}

const (
	stageConnection = "Kiểm tra kết nối" // followed by the platform's account noun, e.g. "Page"
	stageContent    = "Kiểm tra nội dung"
	stageQueue      = "Hàng đợi"
)

// errQueuedTooLong marks a post whose job was lost for so long that it is not sent any more.
var errQueuedTooLong = errors.New("queued for too long")

// failedStage names the publishing step that failed. Without any step, nothing was sent to the platform yet.
func failedStage(outcome *domain.PublishResult) string {
	if outcome == nil || len(outcome.Steps) == 0 {
		return stageContent
	}
	// A step can succeed and still return an unusable answer: then the last one is where it stopped.
	failed := outcome.Steps[len(outcome.Steps)-1]
	for _, s := range outcome.Steps {
		if s.Error != nil {
			failed = s
			break
		}
	}
	if failed.Stage != "" {
		return failed.Stage
	}
	action := failed.Action
	if n, ok := strings.CutPrefix(action, "UPLOAD_ALBUM_PHOTO_"); ok {
		return "Tải ảnh " + n + " của album"
	}
	switch {
	case action == "PUBLISH_FEED":
		return "Đăng bài viết"
	case strings.HasPrefix(action, "PUBLISH_SINGLE_PHOTO"):
		return "Đăng ảnh"
	case action == "PUBLISH_ALBUM_FEED":
		return "Đăng album"
	case action == "PUBLISH_VIDEO_URL":
		return "Đăng video"
	case action == "REEL_UPLOAD_START", action == "CHUNK_VIDEO_START":
		return "Mở phiên tải video"
	case action == "REEL_UPLOAD_TRANSFER", strings.HasPrefix(action, "CHUNK_VIDEO_TRANSFER"):
		return "Tải video lên Facebook"
	case action == "REEL_UPLOAD_FINISH", action == "CHUNK_VIDEO_FINISH":
		return "Xuất bản video"
	}
	return action
}

// isDisconnected reports whether a run ended because its channel has to be connected again.
func isDisconnected(reason error) bool {
	var corrupt *credentials.CorruptError
	return errors.Is(reason, errChannelDisconnected) || errors.Is(reason, credentials.ErrChannelDisconnected) || errors.As(reason, &corrupt)
}

// failureReason is one short line: plain words for the errors that need a known action, else the platform's message.
func failureReason(desc domain.PlatformDescriptor, err error) string {
	var limit limitReason
	switch {
	case errors.As(err, &limit):
		return string(limit)
	case errors.Is(err, credentials.ErrAccountChanged):
		return accountChanged(desc) + ", cần kết nối lại " + desc.DisplayName
	case isDisconnected(err):
		return disconnectedReason(desc)
	case errors.Is(err, credentials.ErrCredentialUnavailable):
		return "chưa làm mới được kết nối " + desc.DisplayName
	case errors.Is(err, credentials.ErrPlatformNotConfigured):
		return "PostPilot chưa cấu hình " + desc.DisplayName
	case errors.Is(err, errAccessRefused):
		return desc.DisplayName + " từ chối quyền truy cập của " + desc.AccountNoun
	case errors.Is(err, errThrottled):
		return throttledReason(desc)
	case mediaReason(err) != "":
		return mediaReason(err)
	case errors.Is(err, errInterrupted):
		return "PostPilot bị ngắt giữa lúc đăng"
	case errors.Is(err, errQueuedTooLong):
		return "kẹt hơn 24 giờ, chưa gửi lên " + desc.DisplayName
	case errors.Is(err, errCommentsHeld):
		return "chưa gửi vì bài bị thay đổi trong lúc đăng"
	case errors.Is(err, errNotRecorded):
		return "chưa gửi vì chưa ghi được kết quả đăng"
	case errors.Is(err, errCommentsNoID):
		return "chưa gửi vì " + desc.DisplayName + " không cho biết mã bài"
	}
	var platErr domain.PublisherError
	if !errors.As(err, &platErr) {
		return snippet(err.Error())
	}
	code := platErr.ErrorCode()
	switch {
	case platErr.IsTokenInvalid():
		return disconnectedReason(desc)
	case platErr.IsRateLimited():
		return throttledReason(desc)
	case operatorText(err) != "":
		return operatorText(err)
	case code == 368:
		return desc.DisplayName + " đang tạm chặn " + desc.AccountNoun
	case code == 10 || (code >= 200 && code < 300):
		return desc.AccountNoun + " thiếu quyền, cần kết nối lại " + desc.DisplayName
	}
	msg := err.Error()
	var r interface{ Reason() string }
	if errors.As(err, &r) {
		msg = r.Reason()
	}
	return fmt.Sprintf("%s (mã %d)", snippet(msg), code)
}

// mediaReason is what is wrong with the files of a post; "": nothing.
func mediaReason(err error) string {
	switch {
	case errors.Is(err, domain.ErrMediaNotFound):
		return "không tìm thấy tệp của bài trong PostPilot"
	case errors.Is(err, domain.ErrMediaChanged):
		return "tệp của bài bị thay sau khi duyệt"
	case errors.Is(err, errMediaUnread):
		return "chưa đọc được tệp của bài"
	case errors.Is(err, errNoStorage):
		return "PostPilot chưa cấu hình nơi lưu tệp"
	}
	return ""
}

// plainReason is the part of a failure that was written for people: about the files of the post, or by the adapter; "" if
// there is none.
func plainReason(err error) string {
	if reason := mediaReason(err); reason != "" {
		return reason
	}
	return operatorText(err)
}

// storedReason is what is kept of a failure for the authors of the post, who do not read these messages: the words for
// people, if there are any, and what happened exactly.
func storedReason(err error) string {
	if own := plainReason(err); own != "" {
		return explained(own, err)
	}
	return err.Error()
}

// operatorText is the adapter's own text about a failure; "" if it has none.
func operatorText(err error) string {
	var own domain.OperatorError
	if errors.As(err, &own) {
		return own.OperatorText()
	}
	return ""
}

func explained(reason string, err error) string { return reason + " (" + err.Error() + ")" }

// wording is the platform's operator vocabulary for a channel. A platform without an adapter in this
// process still gets a readable line.
func (p *Processor) wording(channel domain.Channel) domain.PlatformDescriptor {
	if desc, ok := p.registry.Describe(channel.Platform); ok {
		return desc
	}
	return domain.PlatformDescriptor{Platform: channel.Platform, DisplayName: string(channel.Platform), AccountNoun: "Kênh"}
}

func throttledReason(desc domain.PlatformDescriptor) string {
	return "đã chạm giới hạn của " + desc.DisplayName
}

// disconnectedReason tells the operator which account to reconnect, and where.
func disconnectedReason(desc domain.PlatformDescriptor) string {
	return desc.AccountNoun + " mất kết nối, cần kết nối lại " + desc.DisplayName
}

// snippet is a one-line preview of a longer text.
func snippet(text string) string {
	const max = 120
	text = strings.Join(strings.Fields(text), " ")
	if r := []rune(text); len(r) > max {
		return string(r[:max]) + "…"
	}
	return text
}
