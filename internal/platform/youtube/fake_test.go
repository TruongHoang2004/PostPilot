package youtube

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/platform/youtube/youtubetest"
)

const accessToken = youtubetest.AccessToken

type fault = youtubetest.Fault

func newFakeYouTube(t *testing.T) (*youtubetest.Server, *Adapter) {
	t.Helper()
	y := youtubetest.New(t)
	a, err := New(Config{UploadsPerWorkspace: 20, MaxVideoBytes: 1 << 30, APIBaseURL: y.URL, OAuthBaseURL: y.URL})
	if err != nil {
		t.Fatal(err)
	}
	a.cfg.Pause = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	return y, a
}

// post is one post of PostPilot with its file, across several calls of Publish as the worker makes them.
type post struct {
	t        *testing.T
	adapter  *Adapter
	post     *domain.Post
	file     []byte
	version  string
	handle   domain.PublishHandle
	saved    int
	noSave   map[int]bool // saves that fail
	openFail func(offset int64) error
	body     func(rest []byte) io.ReadCloser // nil: the storage delivers at once
	onlyAsk  bool
	token    string
}

func newPost(t *testing.T, a *Adapter, size int) *post {
	file := make([]byte, size)
	for i := range file {
		file[i] = byte(i*7 + i>>8)
	}
	return &post{t: t, adapter: a, file: file, version: `"9b2cf535f27731c974343645a3985328"`, noSave: map[int]bool{}, token: accessToken,
		post: &domain.Post{Content: "Mô tả", MediaType: domain.MediaTypeVideo, MediaURLs: []string{"https://media.example/a.mp4"},
			PlatformOptions: domain.PlatformOptions{domain.PlatformYouTube: json.RawMessage(`{"title":"Tiêu đề","privacy":"unlisted","made_for_kids":false}`)}}}
}

var errNotSaved = errors.New("not saved")

func (p *post) publish(ctx context.Context) (*domain.PublishResult, error) {
	p.t.Helper()
	result, err := p.adapter.Publish(ctx, domain.PublishRequest{AccessToken: p.token, Channel: domain.Channel{ExternalID: youtubetest.Channel}, Post: p.post, Handle: p.handle, OnlyAsk: p.onlyAsk,
		SaveHandle: func(h domain.PublishHandle) error {
			if p.saved++; p.noSave[p.saved] {
				return errNotSaved
			}
			p.handle = h
			return nil
		},
		OpenMedia: func(_ context.Context, address string, offset int64) (*domain.MediaStream, error) {
			if address != p.post.MediaURLs[0] {
				p.t.Errorf("opened %s", address)
			}
			if p.openFail != nil {
				if err := p.openFail(offset); err != nil {
					return nil, err
				}
			}
			body := io.NopCloser(bytes.NewReader(p.file[offset:]))
			if p.body != nil {
				body = p.body(p.file[offset:])
			}
			return &domain.MediaStream{MediaInfo: domain.MediaInfo{Size: int64(len(p.file)), Version: p.version}, Body: body}, nil
		},
	})
	p.checkSecrets(result, err)
	return result, err
}

// stallOnce gives up a transfer quickly when nothing moves, and has patience after the first interruption: a busy machine
// must not break the next one off too. resting is what goes on in the meantime.
func stallOnce(a *Adapter, resting func()) {
	a.stall = 100 * time.Millisecond
	a.cfg.Pause = func(ctx context.Context, _ time.Duration) error {
		a.stall = time.Minute
		resting()
		return ctx.Err()
	}
}

// delivery is the storage of a post that is slow, or fails after a part of the file.
type delivery struct {
	parts  [][]byte
	pause  time.Duration // before each part
	end    error         // after the last part; nil: nothing more comes, until the body is closed
	closed chan struct{}
	once   sync.Once
}

func deliver(end error, pause time.Duration, parts ...[]byte) *delivery {
	return &delivery{parts: parts, pause: pause, end: end, closed: make(chan struct{})}
}

func (d *delivery) Read(p []byte) (int, error) {
	if len(d.parts) == 0 {
		if d.end == nil {
			<-d.closed
			return 0, errors.New("read on a closed body")
		}
		return 0, d.end
	}
	time.Sleep(d.pause)
	n := copy(p, d.parts[0])
	if d.parts[0] = d.parts[0][n:]; len(d.parts[0]) == 0 {
		d.parts = d.parts[1:]
	}
	return n, nil
}

func (d *delivery) Close() error {
	d.once.Do(func() { close(d.closed) })
	return nil
}

// ending is a file whose first read finds that the run has ended.
type ending context.CancelFunc

func (e ending) Read([]byte) (int, error) { e(); return 0, context.Canceled }
func (ending) Close() error               { return nil }

// checkSecrets looks for everything that must not leave the adapter.
func (p *post) checkSecrets(result *domain.PublishResult, err error) {
	p.t.Helper()
	texts := []string{fmt.Sprint(err), result.Remark}
	if e, ok := asAPIError(err); ok {
		texts = append(texts, e.OperatorText())
		if e.OperatorText() == "" {
			p.t.Errorf("operators read nothing about %v", err)
		}
	}
	for _, s := range result.Steps {
		texts = append(texts, s.Action, s.Stage, s.RequestSummary, s.RawResponse, fmt.Sprint(s.Error))
		if s.Stage == "" {
			p.t.Errorf("step %s has no stage", s.Action)
		}
	}
	for _, text := range texts {
		for _, secret := range []string{accessToken, "ya29", "upload_id", "upload-id", "secret", "127.0.0.1", "http://", "https://"} {
			if strings.Contains(text, secret) {
				p.t.Errorf("%q holds %q", text, secret)
			}
		}
	}
}

func onlyVideo(t *testing.T, y *youtubetest.Server, content []byte) youtubetest.Video {
	t.Helper()
	videos := y.Videos()
	if len(videos) != 1 {
		t.Fatalf("%d videos, calls %q", len(videos), y.Calls())
	}
	if !bytes.Equal(videos[0].Content, content) {
		t.Fatalf("the video at YouTube is another one: %d bytes of %d", len(videos[0].Content), len(content))
	}
	return videos[0]
}

func queryOf(t *testing.T, address string) (string, url.Values) {
	t.Helper()
	u, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	query := u.Query()
	u.RawQuery = ""
	return u.String(), query
}
