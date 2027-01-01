package youtube

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/platform/rest"
)

// A video goes to YouTube in one upload session. The session is stored before the first byte is sent, and from then on
// only this session is used: it can always say how much has arrived, and what the video is called once all of it has. So
// a post becomes at most one video, whatever is cut or lost in between.

// Keys of the publish handle: first the session and the file it gets, then the video.
const (
	keySession = "session"
	keyFile    = "file"
	keyVideo   = "video"
)

const (
	maxFailures  = 5                          // in a row, without a new byte
	maxTransfers = 200                        // per attempt, whatever they bring
	stallLimit   = 90 * time.Second           // a transfer in which nothing moves is cut
	longestPause = time.Minute                // a longer one is left to the next attempt
	contentType  = "application/octet-stream" // YouTube finds out itself; the type in PostPilot is what the browser said
)

type upload struct {
	*Adapter
	req         domain.PublishRequest
	result      domain.PublishResult
	sessionOpen bool
}

// Publish implements domain.PublisherPort. A published video is one that YouTube has processed: before that, a viewer
// sees none.
func (a *Adapter) Publish(ctx context.Context, req domain.PublishRequest) (*domain.PublishResult, error) {
	u := &upload{Adapter: a, req: req}
	var err error
	switch {
	case len(req.Handle) == 0:
		err = u.start(ctx)
	case req.Handle[keyVideo] != "":
		err = u.status(ctx, req.Handle[keyVideo])
	case req.Handle[keySession] != "":
		err = u.resume(ctx, req.Handle[keySession], req.Handle[keyFile])
	default:
		err = fmt.Errorf("youtube: the publication is not named: %w", domain.ErrOutcomeUnknown)
	}
	return &u.result, err
}

func (u *upload) start(ctx context.Context) error {
	post := u.req.Post
	video, err := checkText(post.Content, post.LinkURL, post.PlatformOptions[domain.PlatformYouTube])
	if err != nil || len(post.MediaURLs) != 1 {
		return &apiError{call: "check the post", detail: "the post does not fit YouTube", text: "bài thiếu thông tin YouTube cần"}
	}
	file, err := u.open(ctx, 0)
	if err != nil {
		return err
	}
	defer file.Body.Close()
	if file.Size > u.cfg.MaxVideoBytes {
		return &apiError{call: "check the post", detail: "the file is too large", text: fmt.Sprintf("video lớn hơn %d MB", u.cfg.MaxVideoBytes>>20)}
	}
	session, err := u.startSession(ctx, video, file.Size)
	if err != nil {
		return err
	}
	sent := sentFile{file.Size, file.Version}
	if err := u.req.SaveHandle(domain.PublishHandle{keySession: session, keyFile: sent.String()}); err != nil {
		return err
	}
	u.sessionOpen = true
	return u.transfer(ctx, session, sent, file)
}

// resume continues an upload. All of it may have arrived already.
func (u *upload) resume(ctx context.Context, session, file string) error {
	sent, ok := readSentFile(file)
	if !ok || !u.trusted(session) {
		return fmt.Errorf("youtube: the stored session is not usable: %w", domain.ErrOutcomeUnknown)
	}
	u.sessionOpen = true
	return u.transfer(ctx, session, sent, nil)
}

// sentFile is the file a session gets. In the handle it is one long value, because the worker takes every value of a
// handle for a secret and would black out a bare number everywhere.
type sentFile struct {
	size    int64
	version string
}

func (f sentFile) String() string {
	return "size " + strconv.FormatInt(f.size, 10) + " version " + f.version
}

func readSentFile(text string) (f sentFile, ok bool) {
	size, version, ok := strings.Cut(strings.TrimPrefix(text, "size "), " version ")
	n, err := strconv.ParseInt(size, 10, 64)
	return sentFile{n, version}, ok && err == nil && n > 0
}

func (u *upload) open(ctx context.Context, from int64) (*domain.MediaStream, error) {
	file, err := u.req.OpenMedia(ctx, u.req.Post.MediaURLs[0], from)
	switch {
	case errors.Is(err, domain.ErrMediaNotFound), errors.Is(err, domain.ErrMediaChanged):
		u.result.Dead = u.sessionOpen // it never becomes a video without the rest of its file
		return nil, err
	case err != nil:
		return nil, unreadable("PostPilot cannot read it")
	}
	return file, nil
}

// startSession tells YouTube about the video. No byte is sent, so a lost answer costs nothing but a unit of the quota.
func (u *upload) startSession(ctx context.Context, video options, size int64) (session string, err error) {
	const call = "start the upload"
	metadata, err := json.Marshal(map[string]any{
		"snippet": map[string]any{"title": video.Title, "description": u.req.Post.Content},
		"status":  map[string]any{"privacyStatus": video.Privacy, "selfDeclaredMadeForKids": *video.MadeForKids, "containsSyntheticMedia": video.SyntheticMedia},
	})
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, u.reply)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.cfg.APIBaseURL+"/upload/youtube/v3/videos?uploadType=resumable&part=snippet,status", bytes.NewReader(metadata))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json; charset=UTF-8")
	req.Header.Set("X-Upload-Content-Length", strconv.FormatInt(size, 10))
	req.Header.Set("X-Upload-Content-Type", contentType)
	answer, err := u.do(req)
	defer func() {
		u.step("YOUTUBE_START", "Mở phiên tải video", fmt.Sprintf("title of %d characters, %s, %d bytes", len([]rune(video.Title)), video.Privacy, size), answer, nil, err)
	}()
	switch {
	case err != nil:
		return "", silence(call, err)
	case answer.Status != http.StatusOK:
		return "", u.refusal(call, answer)
	case !u.trusted(answer.Header.Get("Location")):
		return "", unclear(call, answer.Status, "no usable upload address")
	}
	return answer.Header.Get("Location"), nil
}

// trusted reports whether an upload address is one of Google's: the token and the video go there.
func (u *upload) trusted(session string) bool {
	address, err := url.Parse(session)
	if err != nil || !rest.SafeAddress(session) {
		return false
	}
	api, err := url.Parse(u.cfg.APIBaseURL)
	return err == nil && address.Host == api.Host || address.Scheme == "https" && strings.HasSuffix(address.Hostname(), ".googleapis.com")
}

// receipt is what YouTube has of a file: a part of it, or all, and then the video has an id.
type receipt struct {
	bytes int64
	video string
}

// transfer sends the file until YouTube has all of it. A new session has nothing yet, and opened is the file at its start.
// For an older one it is nil.
func (u *upload) transfer(ctx context.Context, session string, file sentFile, opened *domain.MediaStream) error {
	var has int64
	known, failures := opened != nil, 0 // known: has is what YouTube has said last
	for n := 0; n < maxTransfers; n++ {
		sending := known && has < file.size
		if sending && u.req.OnlyAsk {
			return &apiError{call: "ask about the upload", detail: fmt.Sprintf("%d of %d bytes have arrived", has, file.size), text: "YouTube chưa nhận đủ video"}
		}
		var got receipt
		var err error
		if sending {
			got, err = u.send(ctx, session, file, has, opened)
			opened = nil
		} else {
			got, err = u.ask(ctx, session, file.size)
		}
		failed, _ := asAPIError(err)
		switch {
		case err == nil && got.video != "":
			// When this fails the session stays stored, and it goes on answering with the id.
			_ = u.req.SaveHandle(domain.PublishHandle{keyVideo: got.video})
			u.result.Pending = true
			return nil
		case err == nil && !sending && got.bytes == file.size: // YouTube has everything, and names the video later
			u.result.Pending = true
			return nil
		case err == nil && got.bytes > has:
			has, known, failures = got.bytes, true, 0
			continue
		case err == nil && !sending: // now it is known where to go on
			has, known = got.bytes, true
			continue
		case err == nil: // a part arrived and brought nothing
			has = got.bytes
			failed = &apiError{call: "send the video", detail: "no progress", text: textUnclear, retry: true}
		case failed == nil || !failed.retry:
			return err
		default:
			known = false
		}
		failures++
		pause := max(time.Second<<(failures-1), failed.after)
		if failures == maxFailures || pause > longestPause {
			return failed
		}
		if err := u.cfg.Pause(ctx, pause); err != nil {
			return err
		}
	}
	return &apiError{call: "send the video", detail: "too many interruptions", text: textNoAnswer, retry: true}
}

// send transfers the file from a byte on, from opened if it is there already. The storage is read exactly as fast as
// YouTube takes it.
func (u *upload) send(ctx context.Context, session string, file sentFile, from int64, opened *domain.MediaStream) (receipt, error) {
	if opened == nil {
		var err error
		if opened, err = u.open(ctx, from); err != nil {
			return receipt{}, err
		}
		if (sentFile{opened.Size, opened.Version}) != file {
			opened.Body.Close()
			u.result.Dead = true // the rest would belong to another video, and without it there is none
			return receipt{}, &apiError{call: "send the video", detail: "the file has changed", text: "tệp của bài bị thay trong lúc tải lên"}
		}
	}
	sending, cancel := context.WithCancel(ctx)
	defer cancel()
	body := &source{file: opened.Body, run: ctx, limit: u.stall}
	body.guard = time.AfterFunc(u.stall, func() {
		body.stop() // net/http would wait for a read that hangs
		cancel()
	})
	defer body.guard.Stop()
	rest := file.size - from
	header := http.Header{"Content-Type": {contentType}}
	if from > 0 {
		header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, file.size-1, file.size))
	}
	return u.put(sending, "YOUTUBE_SEND", "send the video", fmt.Sprintf("%d bytes from %d", rest, from), session, header, body, rest, file.size)
}

// source is the file of a transfer. It postpones the end of the transfer as long as something moves, and knows when it was
// the storage that did not deliver: for the transfer that looks as if YouTube did not answer.
type source struct {
	file  io.ReadCloser
	run   context.Context // of the attempt: when it has ended, nobody is to blame
	guard *time.Timer
	limit time.Duration

	mu      sync.Mutex
	reading bool
	closed  bool
	fault   string // of the storage
}

func (s *source) Read(p []byte) (int, error) {
	s.mu.Lock()
	s.reading = true
	s.mu.Unlock()
	n, err := s.file.Read(p)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reading = false
	if err != nil && err != io.EOF && !s.closed && s.run.Err() == nil {
		s.fault = "it broke off"
	}
	s.guard.Reset(s.limit)
	return n, err
}

// Close is also called by net/http, when the transfer has ended: what a read says after that is not about the storage.
func (s *source) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	return s.file.Close()
}

// stop ends a transfer in which nothing moves.
func (s *source) stop() {
	s.mu.Lock()
	if s.reading && !s.closed {
		s.fault = "nothing more came"
	}
	s.mu.Unlock()
	s.Close()
}

// broken says what was wrong with the storage; "": nothing.
func (s *source) broken() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fault
}

// ask asks how much of the file has arrived.
func (u *upload) ask(ctx context.Context, session string, size int64) (receipt, error) {
	ctx, cancel := context.WithTimeout(ctx, u.reply)
	defer cancel()
	header := http.Header{"Content-Range": {fmt.Sprintf("bytes */%d", size)}}
	return u.put(ctx, "YOUTUBE_ASK", "ask about the upload", "how much has arrived", session, header, http.NoBody, 0, size)
}

func (u *upload) put(ctx context.Context, action, call, summary, session string, header http.Header, body io.ReadCloser, length, size int64) (got receipt, err error) {
	defer body.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, session, body)
	if err != nil {
		return receipt{}, fmt.Errorf("youtube: the session is not usable: %w", domain.ErrOutcomeUnknown)
	}
	req.Header, req.ContentLength = header, length
	answer, err := u.do(req)
	defer func() {
		u.step(action, "Tải video lên YouTube", summary, answer, map[string]any{"received": got.bytes, "of": size}, err)
	}()
	if err != nil {
		if file, ok := body.(*source); ok && file.broken() != "" {
			return receipt{}, unreadable(file.broken())
		}
		return receipt{}, silence(call, err)
	}
	switch answer.Status {
	case http.StatusOK, http.StatusCreated:
		var video struct {
			ID      string `json:"id"`
			Snippet struct {
				Channel string `json:"channelId"`
			} `json:"snippet"`
		}
		if json.Unmarshal(answer.Body, &video) != nil || !videoID.MatchString(video.ID) {
			return receipt{}, unclear(call, answer.Status, "no video id") // asking the session gives the same answer again
		}
		if at := video.Snippet.Channel; at != "" && at != u.req.Channel.ExternalID {
			return receipt{}, &apiError{call: call, detail: "the video is on another channel", text: "YouTube đưa video vào một kênh khác", public: true}
		}
		return receipt{bytes: size, video: video.ID}, nil
	case http.StatusPermanentRedirect: // 308 means "resume incomplete" here
		received, ok := receivedBytes(answer.Header.Get("Range"), size)
		if !ok {
			return receipt{}, unclear(call, answer.Status, "no usable range")
		}
		return receipt{bytes: received}, nil
	case http.StatusNotFound, http.StatusGone: // finished long ago, or lost: nobody can say
		return receipt{}, fmt.Errorf("youtube: the upload session is gone: %w", domain.ErrOutcomeUnknown)
	}
	refused := u.refusal(call, answer)
	// After any other refusal, for example of the token, the video may exist: the session stays and is asked again.
	u.result.Dead = refused.aboutTheVideo()
	return receipt{}, refused
}

var videoID = regexp.MustCompile(`^[A-Za-z0-9_-]{5,64}$`)

// receivedBytes reads "bytes=0-N". No header at all means that nothing has arrived.
func receivedBytes(header string, size int64) (int64, bool) {
	if header == "" {
		return 0, true
	}
	last, ok := strings.CutPrefix(strings.TrimPrefix(header, "bytes="), "0-")
	n, err := strconv.ParseInt(last, 10, 64)
	if !ok || err != nil || n < 0 || n >= size {
		return 0, false
	}
	return n + 1, true
}

// status asks what became of a video that has arrived completely.
func (u *upload) status(ctx context.Context, id string) (err error) {
	const call = "ask about the video"
	ctx, cancel := context.WithTimeout(ctx, u.reply)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.cfg.APIBaseURL+"/youtube/v3/videos?"+url.Values{"part": {"status"}, "id": {id}}.Encode(), nil)
	if err != nil {
		return err
	}
	answer, err := u.do(req)
	known := map[string]any{}
	defer func() { u.step("YOUTUBE_STATUS", "Xử lý video", "", answer, known, err) }()
	if err != nil {
		return silence(call, err)
	}
	if answer.Status != http.StatusOK {
		return u.refusal(call, answer)
	}
	var videos struct {
		Items []struct {
			Status struct {
				Upload    string `json:"uploadStatus"`
				Privacy   string `json:"privacyStatus"`
				Failure   string `json:"failureReason"`
				Rejection string `json:"rejectionReason"`
			} `json:"status"`
		} `json:"items"`
	}
	if json.Unmarshal(answer.Body, &videos) != nil {
		return unclear(call, answer.Status, "the answer is not readable")
	}
	if len(videos.Items) == 0 { // not listed yet, or its owner has deleted it
		known["found"], u.result.Pending = false, true
		return nil
	}
	state := videos.Items[0].Status
	reason := ""
	for _, r := range []string{state.Failure, state.Rejection} {
		if word.MatchString(r) {
			reason = r
		}
	}
	known["upload_status"], known["reason"] = "unknown", reason
	if word.MatchString(state.Upload) {
		known["upload_status"] = state.Upload
	}
	switch state.Upload {
	case "processed":
		u.result.ExternalPostID = id
		wanted, _ := readOptions(u.req.Post.PlatformOptions[domain.PlatformYouTube])
		if shown := visibilities[state.Privacy]; shown != "" && state.Privacy != wanted.Privacy {
			known["privacy"] = state.Privacy
			u.result.Remark = "YouTube đang để video ở chế độ " + shown
		}
		return nil
	case "failed", "rejected", "deleted":
		u.result.Dead = true
		text := endTexts[reason]
		if text == "" {
			text = endTexts[state.Upload]
		}
		return &apiError{call: call, detail: strings.TrimSpace(state.Upload + " " + reason), text: text}
	}
	u.result.Pending = true
	return nil
}

// visibilities are what the studio calls them.
var visibilities = map[string]string{"public": "Công khai", "unlisted": "Ai có link", "private": "Riêng tư"}

// endTexts say why a video that has arrived will never be seen.
var endTexts = map[string]string{
	"failed":   "YouTube không xử lý được video",
	"rejected": "YouTube từ chối video",
	"deleted":  "video đã bị xoá trên YouTube",

	"codec":         "YouTube không đọc được định dạng video",
	"conversion":    "YouTube không chuyển đổi được video",
	"emptyFile":     "tệp video rỗng",
	"invalidFile":   "YouTube không đọc được tệp này",
	"tooSmall":      "tệp video quá nhỏ",
	"uploadAborted": "lượt tải lên YouTube bị ngắt",

	"claim":                    "YouTube từ chối vì bản quyền",
	"copyright":                "YouTube từ chối vì bản quyền",
	"duplicate":                "YouTube từ chối vì trùng một video đã có",
	"inappropriate":            "YouTube từ chối vì nội dung không phù hợp",
	"legal":                    "YouTube từ chối vì lý do pháp lý",
	"length":                   "video quá dài với kênh này",
	"termsOfUse":               "YouTube từ chối vì vi phạm điều khoản",
	"trademark":                "YouTube từ chối vì vi phạm nhãn hiệu",
	"uploaderAccountClosed":    "tài khoản YouTube đã đóng",
	"uploaderAccountSuspended": "tài khoản YouTube đang bị khoá",
}

func (u *upload) do(req *http.Request) (rest.Answer, error) {
	req.Header.Set("Authorization", "Bearer "+u.req.AccessToken)
	return rest.Do(u.http, req)
}

// step records a call. known are the parts of the answer that are safe to keep.
func (u *upload) step(action, stage, summary string, answer rest.Answer, known map[string]any, err error) {
	if known == nil {
		known = map[string]any{}
	}
	if reason := reasonOf(answer.Body); reason != "" {
		known["reason"] = reason
	}
	raw, _ := json.Marshal(known)
	u.result.Steps = append(u.result.Steps, domain.PublishStepOutcome{Action: action, Stage: stage, RequestSummary: summary,
		HTTPStatus: answer.Status, RawResponse: string(raw), DurationMs: answer.Took.Milliseconds(), Error: err})
}
