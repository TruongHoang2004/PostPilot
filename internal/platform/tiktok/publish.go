package tiktok

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// One call starts everything: TikTok fetches the video itself and puts it into the inbox of the account. Only the answer
// names the publication, so a lost answer leaves a video nobody can ask about. That is the one case in which a person has
// to look. With a name there is never another start.

const keyPublication = "publish_id"

// startTimeout is long, because giving up on the answer costs a person's time.
const startTimeout = time.Minute

const (
	stageStart  = "Gửi video lên TikTok"
	stageStatus = "Kiểm tra trạng thái trên TikTok"
)

var (
	publicationForm = regexp.MustCompile(`^[!-~]{1,256}$`)
	postForm        = regexp.MustCompile(`^[0-9]{1,20}$`)
	logForm         = regexp.MustCompile(`^[A-Za-z0-9]{1,64}$`)
)

type publication struct {
	*Adapter
	req    domain.PublishRequest
	result domain.PublishResult
}

// Publish implements domain.PublisherPort. A published video is one that the owner of the account has posted.
func (a *Adapter) Publish(ctx context.Context, req domain.PublishRequest) (*domain.PublishResult, error) {
	p := &publication{Adapter: a, req: req}
	var err error
	switch {
	case len(req.Handle) == 0:
		err = p.start(ctx)
	case req.Handle[keyPublication] != "":
		err = p.status(ctx, req.Handle[keyPublication])
	default:
		err = fmt.Errorf("tiktok: the publication is not named: %w", domain.ErrOutcomeUnknown)
	}
	return &p.result, err
}

func (p *publication) start(ctx context.Context) error {
	post := p.req.Post
	if _, err := readOptions(post.PlatformOptions[domain.PlatformTikTok]); err != nil || post.LinkURL != "" || len(post.MediaURLs) != 1 {
		return &apiError{call: "check the post", detail: "the post does not fit TikTok", text: "bài thiếu thông tin TikTok cần"}
	}
	address, err := p.req.MediaAddress(ctx, post.MediaURLs[0])
	switch {
	case errors.Is(err, domain.ErrMediaNotFound), errors.Is(err, domain.ErrMediaChanged):
		return err
	case err != nil:
		return &apiError{call: "find the file", detail: "PostPilot cannot find it", text: "chưa đọc được tệp của bài", retry: true}
	}
	name, err := p.send(ctx, address)
	if err != nil {
		return err
	}
	if err := p.req.SaveHandle(domain.PublishHandle{keyPublication: name}); err != nil {
		return err
	}
	p.result.Pending = true
	return nil
}

// send tells TikTok where the video is, and returns TikTok's name for the publication.
func (p *publication) send(ctx context.Context, address string) (name string, err error) {
	const call = "send the video"
	body, err := json.Marshal(map[string]any{"source_info": map[string]string{"source": "PULL_FROM_URL", "video_url": address}})
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	got, err := p.ask(ctx, p.req.AccessToken, http.MethodPost, "/v2/post/publish/inbox/video/init/", body)
	defer func() { p.step("TIKTOK_INBOX_INIT", stageStart, got, nil, err) }()
	if err != nil {
		return "", silence(call, err)
	}
	if !got.ok() {
		return "", refused(call, got)
	}
	var data struct {
		PublishID string `json:"publish_id"`
	}
	if json.Unmarshal(got.data, &data) != nil || !publicationForm.MatchString(data.PublishID) {
		return "", unreadable(call, got)
	}
	return data.PublishID, nil
}

// status asks what became of the video.
func (p *publication) status(ctx context.Context, name string) (err error) {
	const call = "ask about the video"
	body, err := json.Marshal(map[string]string{"publish_id": name})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	got, err := p.ask(ctx, p.req.AccessToken, http.MethodPost, "/v2/post/publish/status/fetch/", body)
	known := map[string]any{}
	defer func() { p.step("TIKTOK_STATUS", stageStatus, got, known, err) }()
	if err != nil {
		return asking(silence(call, err), "")
	}
	if !got.ok() {
		return asking(refused(call, got), got.word)
	}
	var data struct {
		Status     string          `json:"status"`
		FailReason string          `json:"fail_reason"`
		PublicIDs  json.RawMessage `json:"publicaly_available_post_id"` // TikTok's spelling
	}
	if json.Unmarshal(got.data, &data) != nil || data.Status == "" {
		return asking(unreadable(call, got), "")
	}
	known["status"] = "unknown"
	if state := wordOf(data.Status); state != "" {
		known["status"] = state
	}
	switch data.Status {
	case "PUBLISH_COMPLETE":
		if p.result.ExternalPostID = publicID(data.PublicIDs); p.result.ExternalPostID == "" {
			p.result.PublishedWithoutID = true // a private video, or one TikTok still has to look at
		}
		return nil
	case "FAILED":
		p.result.Dead = true
		reason := wordOf(data.FailReason)
		known["fail_reason"] = reason
		return failed(call, reason)
	}
	p.result.Pending = true
	p.result.HandedOver = data.Status == "SEND_TO_USER_INBOX"
	return nil
}

// publicID reads the id of the public post out of TikTok's list. The ids need all 64 bits.
func publicID(raw json.RawMessage) string {
	var ids []json.Number
	if json.Unmarshal(raw, &ids) != nil || len(ids) == 0 || !postForm.MatchString(ids[0].String()) || ids[0] == "0" {
		return ""
	}
	return ids[0].String()
}

// step records a call. known are the parts of the answer that are safe to keep.
func (p *publication) step(action, stage string, got reply, known map[string]any, err error) {
	if known == nil {
		known = map[string]any{}
	}
	if got.word != "" {
		known["code"] = got.word
	}
	if got.logID != "" {
		known["log_id"] = got.logID
	}
	raw, _ := json.Marshal(known)
	p.result.Steps = append(p.result.Steps, domain.PublishStepOutcome{Action: action, Stage: stage, HTTPStatus: got.Status,
		RawResponse: string(raw), DurationMs: got.Took.Milliseconds(), Error: err})
}
