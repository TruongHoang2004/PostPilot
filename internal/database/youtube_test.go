package database_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/platform/youtube"
	"github.com/TruongHoang2004/PostPilot/internal/platform/youtube/youtubetest"
	"github.com/TruongHoang2004/PostPilot/internal/worker"
)

// Posts on a YouTube channel, from the due scan to their end: the real worker and the real adapter on both stores, against
// a server that behaves like Google's. Whatever happens, one post never becomes two videos that can both be seen, unless a
// person has decided it.

// clips is a storage with one file.
type clips struct {
	mu      sync.Mutex
	data    []byte
	version string
	written time.Time // zero: a day ago
}

func (c *clips) Stat(context.Context, string) (domain.MediaInfo, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	info := domain.MediaInfo{Size: int64(len(c.data)), Version: c.version, Modified: c.written}
	if info.Modified.IsZero() {
		info.Modified = time.Now().Add(-24 * time.Hour)
	}
	return info, nil
}

func (c *clips) Open(ctx context.Context, key string, offset int64) (*domain.MediaStream, error) {
	info, err := c.Stat(ctx, key)
	return &domain.MediaStream{MediaInfo: info, Body: io.NopCloser(bytes.NewReader(c.data[offset:]))}, err
}

func (c *clips) Address(key string) string { return "https://now.example/" + key }

// exchange replaces the file by another one of the same size.
func (c *clips) exchange(written time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.data, c.version, c.written = bytes.Repeat([]byte{7}, len(c.data)), "v2", written
}

const clipURL = "https://media.example/clip.mp4"

// linked gives the world an account that was just connected to the platform of the adapter, and a stored clip.
func (w *world) linked(adapter domain.PublisherPort, account, access, refresh string) *clips {
	w.t.Helper()
	platform, data := adapter.Platform(), make([]byte, 50_000)
	for i := range data {
		data[i] = byte(i % 251)
	}
	files := &clips{data: data, version: "v1"}
	w.real, w.others, w.files, w.now = adapter, []domain.PublisherPort{adapter}, files, time.Now()
	sealed, err := w.cipher.Encrypt(access)
	if err != nil {
		w.t.Fatal(err)
	}
	refresh, err = w.service(w.store).SealRefreshToken(w.org, platform, account, refresh)
	if err != nil {
		w.t.Fatal(err)
	}
	expires := w.now.Add(time.Hour)
	if w.page, err = w.store.UpsertChannel(w.ctx, &domain.Channel{Platform: platform, ExternalID: account, Name: "Kênh A", TokenStatus: domain.TokenStatusActive, IsActive: true,
		EncryptedAccessToken: sealed, TokenExpiresAt: &expires, EncryptedRefreshToken: refresh}); err != nil {
		w.t.Fatal(err)
	}
	if _, err := w.store.CreateMediaAsset(w.ctx, &domain.MediaAsset{FileName: "clip.mp4", StorageKey: "clip.mp4", PublicURL: clipURL, MimeType: "video/mp4", FileSizeBytes: int64(len(data))}); err != nil {
		w.t.Fatal(err)
	}
	return files
}

// release ends all waits that the platform has asked for.
func (w *world) release() {
	w.t.Helper()
	for _, name := range []string{"channel:" + w.page.ID, "platform:" + string(w.page.Platform)} {
		if err := w.queue.Release(w.ctx, w.org, name); err != nil {
			w.t.Fatal(err)
		}
	}
}

// wantPost checks how the post stands and what the operators have read: the first line of every message.
func (w *world) wantPost(id, status, message string, notices ...string) *domain.Post {
	w.t.Helper()
	post := w.read(id)
	if post.Status != status || post.LastErrorMessage != message || !slices.Equal(w.site.notices, notices) {
		w.t.Fatalf("%s\nmessage %q, want %q\nnotices %q, want %q", w.state(id), post.LastErrorMessage, message, w.site.notices, notices)
	}
	return post
}

// wantAsked checks what the platform was asked. How often it was asked the same in a row does not matter.
func (w *world) wantAsked(calls []string, want ...string) {
	w.t.Helper()
	if got := slices.Compact(calls); !slices.Equal(got, want) {
		w.t.Fatalf("the platform was asked\n%q, want\n%q", got, want)
	}
}

type youtubeWorld struct {
	*world
	*youtubetest.Server
	clips *clips
}

func newYouTubeWorld(w *world) *youtubeWorld {
	w.t.Helper()
	y := youtubetest.New(w.t)
	adapter, err := youtube.New(youtube.Config{UploadsPerWorkspace: 20, MaxVideoBytes: 1 << 30, APIBaseURL: y.URL, OAuthBaseURL: y.URL,
		Pause: func(ctx context.Context, _ time.Duration) error { return ctx.Err() }})
	if err != nil {
		w.t.Fatal(err)
	}
	account := unique("UC")
	y.Move(account)
	return &youtubeWorld{world: w, Server: y, clips: w.linked(adapter, account, youtubetest.AccessToken, youtubetest.RefreshToken)}
}

// video is a due post with the clip.
func (w *youtubeWorld) video(change func(*domain.Post)) *domain.Post {
	w.t.Helper()
	return w.duePost(w.page, func(p *domain.Post) {
		p.Content, p.MediaType, p.MediaURLs = "Mô tả", domain.MediaTypeVideo, []string{clipURL}
		p.PlatformOptions = domain.PlatformOptions{domain.PlatformYouTube: json.RawMessage(`{"title":"Món ngon","privacy":"unlisted","made_for_kids":false}`)}
		if change != nil {
			change(p)
		}
	})
}

// round lets a healthy worker do everything that is due, d after the last round.
func (w *youtubeWorld) round(d time.Duration, change ...func(*worker.Limits)) {
	w.t.Helper()
	w.age(d)
	p := w.healthy(change...)
	p.do(w.t, func() { w.tick(p) })
}

func (w *youtubeWorld) wantCalls(want ...string) {
	w.t.Helper()
	w.wantAsked(w.Calls(), want...)
}

// wantOut checks that the post is out as the only video that can be seen, with the clip as it was sent.
func (w *youtubeWorld) wantOut(id string, notices ...string) youtubetest.Video {
	w.t.Helper()
	post, live := w.wantPost(id, domain.PostStatusPublished, "", notices...), w.Live()
	if len(live) != 1 || post.ExternalPostID != live[0].ID || !bytes.Equal(live[0].Content, w.clips.data) {
		w.t.Fatalf("the post is %q, YouTube shows %d videos", post.ExternalPostID, len(live))
	}
	return live[0]
}

func onYouTube(t *testing.T, test func(t *testing.T, w *youtubeWorld)) {
	t.Helper()
	onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) { test(t, newYouTubeWorld(newWorld(t))) })
}

func TestYouTubeVideoIsPublished(t *testing.T) {
	for name, tc := range map[string]struct {
		mediaType, options, locked string
		notice                     string // the end of the message about the post
	}{
		"unlisted video":           {domain.MediaTypeVideo, `{"title":"Món ngon","privacy":"unlisted","made_for_kids":false}`, "", ""},
		"private reel, for kids":   {domain.MediaTypeReel, `{"title":"Món ngon","privacy":"private","made_for_kids":true,"synthetic_media":true}`, "", ""},
		"public, YouTube locks it": {domain.MediaTypeVideo, `{"title":"Món ngon","privacy":"public","made_for_kids":false}`, "private", "YouTube đang để video ở chế độ Riêng tư"},
	} {
		t.Run(name, func(t *testing.T) {
			onYouTube(t, func(t *testing.T, w *youtubeWorld) {
				w.Lock(tc.locked)
				post := w.video(func(p *domain.Post) {
					p.MediaType, p.PlatformOptions = tc.mediaType, domain.PlatformOptions{domain.PlatformYouTube: json.RawMessage(tc.options)}
				})
				w.round(0)
				w.wantPost(post.ID, domain.PostStatusAwaitingPlatform, "")
				w.wantCalls("CHANNEL", "START", "SEND")
				w.round(time.Hour)
				w.wantPost(post.ID, domain.PostStatusAwaitingPlatform, "")
				w.Process("processed", "")
				w.round(time.Hour)
				video := w.wantOut(post.ID, noticePublished)
				w.wantCalls("CHANNEL", "START", "SEND", "STATUS")

				var sent struct {
					Title, Privacy string
					Kids           bool `json:"made_for_kids"`
					Synthetic      bool `json:"synthetic_media"`
				}
				_ = json.Unmarshal([]byte(tc.options), &sent)
				want := map[string]map[string]any{"snippet": {"title": sent.Title, "description": "Mô tả"},
					"status": {"privacyStatus": sent.Privacy, "selfDeclaredMadeForKids": sent.Kids, "containsSyntheticMedia": sent.Synthetic}}
				if fmt.Sprint(video.Metadata) != fmt.Sprint(want) {
					t.Errorf("YouTube was told %v, want %v", video.Metadata, want)
				}
				if text := w.site.texts[0]; !strings.Contains(text, "https://www.youtube.com/watch?v="+video.ID) || strings.Contains(text, "chế độ") != (tc.notice != "") || !strings.Contains(text, tc.notice) {
					t.Errorf("the operators read %q", text)
				}
				logs, err := w.store.ListPublishLogsByPost(w.ctx, post.ID)
				if err != nil || len(logs) != 3 { // the answers "still working" are not kept
					t.Fatalf("%d log entries, %v", len(logs), err)
				}
				for _, l := range logs {
					if l.ErrorCode != 0 || l.HTTPStatus < 200 || l.HTTPStatus > 299 {
						t.Errorf("%+v", l)
					}
				}
			})
		})
	}
}

// The process ends in the middle of the file. Another one sends the rest.
func TestYouTubeUploadGoesOnInAnotherProcess(t *testing.T) {
	const half = 20_000
	for _, name := range []string{"killed", "stopped"} {
		t.Run(name, func(t *testing.T) {
			onYouTube(t, func(t *testing.T, w *youtubeWorld) {
				w.Break(func(call string, n int) *youtubetest.Fault {
					if call != "SEND" || n > 1 {
						return nil
					}
					return &youtubetest.Fault{Keep: true, CutAt: half, Hang: true}
				})
				post, a := w.video(nil), w.healthy(func(l *worker.Limits) { l.Stop = 50 * time.Millisecond })
				a.sched.ScanAndEnqueueDuePosts(w.ctx)
				ctx, stop := context.WithCancel(w.ctx)
				a.Start(ctx)
				eventually(t, func() bool { return w.Received(1) == half }, func() string { return fmt.Sprint(w.Calls()) })
				if name == "killed" {
					a.kill()
				}
				stop()
				if name == "stopped" {
					a.Stop()
				}
				if got := w.read(post.ID); !got.HasPublishHandle() || got.OutcomeUnknown || len(w.site.notices) != 0 {
					t.Fatalf("%s, notices %q", w.state(post.ID), w.site.notices)
				}
				w.round(6 * time.Minute)
				w.round(6 * time.Minute)
				w.Process("processed", "")
				w.round(time.Hour)
				w.wantOut(post.ID, noticePublished)
				w.wantCalls("CHANNEL", "START", "SEND", "ASK", fmt.Sprintf("SEND %d-49999/50000", half), "STATUS")
			})
		})
	}
}

// The answer to the last byte is lost, and then the id of the video cannot be stored.
func TestYouTubeVideoThatNobodyHasNoted(t *testing.T) {
	onYouTube(t, func(t *testing.T, w *youtubeWorld) {
		post, a := w.video(nil), w.healthy()
		w.Break(func(call string, _ int) *youtubetest.Fault {
			if call != "SEND" {
				return nil
			}
			a.mu.Lock()
			defer a.mu.Unlock()
			a.fault = fault{kind: failUnwritten, name: "SavePublishHandle"}
			return &youtubetest.Fault{Mute: true}
		})
		a.do(t, func() { w.tick(a) })
		w.wantPost(post.ID, domain.PostStatusAwaitingPlatform, "")
		w.Process("processed", "")
		w.round(time.Hour)
		w.round(time.Hour)
		w.wantOut(post.ID, noticePublished)
		w.wantCalls("CHANNEL", "START", "SEND", "ASK", "STATUS")
	})
}

func TestYouTubeEndsTheVideo(t *testing.T) {
	onYouTube(t, func(t *testing.T, w *youtubeWorld) {
		post := w.video(nil)
		w.round(0)
		w.Process("rejected", "duplicate")
		w.round(time.Hour)
		const reason = "YouTube từ chối vì trùng một video đã có"
		got := w.wantPost(post.ID, domain.PostStatusFailed, reason+" (youtube: ask about the video: rejected duplicate)", noticeFailed)
		if got.HasPublishHandle() || got.Unconfirmed() || got.NextRetryAt != nil || !strings.Contains(w.site.texts[0], "Lý do: "+reason) || !strings.Contains(w.site.texts[0], "Khâu: Xử lý video") {
			t.Fatalf("%s, the operators read %q", w.state(post.ID), w.site.texts[0])
		}
		w.round(24 * time.Hour)
		w.wantCalls("CHANNEL", "START", "SEND", "STATUS")

		w.person(post.ID, false) // "Đăng ngay": another video
		w.round(0)
		w.Process("processed", "")
		w.round(time.Hour)
		if video := w.wantOut(post.ID, noticeFailed, noticePublished); video.ID != "video000002" {
			t.Fatalf("the post is %s", video.ID)
		}
	})
}

// A channel has uploaded too much today: its posts wait together, and one of them asks whether it is over.
func TestYouTubeTakesNoMoreForNow(t *testing.T) {
	onYouTube(t, func(t *testing.T, w *youtubeWorld) {
		full := true
		w.Break(func(call string, _ int) *youtubetest.Fault {
			if call == "START" && full {
				return youtubetest.Refusal(400, "uploadLimitExceeded")
			}
			return nil
		})
		first, second := w.video(nil), w.video(nil)
		w.round(0)
		for _, post := range []*domain.Post{first, second} {
			got := w.read(post.ID)
			until := got.WaitingUntil()
			if until == nil || (time.Until(*until)-4*time.Hour).Abs() > time.Minute || !strings.HasPrefix(got.LastErrorMessage, "kênh đã đạt giới hạn tải lên của YouTube (") {
				t.Fatalf("%s %q", w.state(post.ID), got.LastErrorMessage)
			}
		}
		if n := strings.Count(strings.Join(w.Calls(), " "), "START"); n != 1 || !slices.Equal(w.site.notices, []string{"⏳ Tạm hoãn", "⏳ Tạm hoãn"}) {
			t.Fatalf("asked %d times, notices %q", n, w.site.notices)
		}
		full = false
		w.release() // the four hours are over
		w.round(4*time.Hour + time.Minute)
		w.round(2 * time.Minute) // the second one, if it had to wait for the first
		w.Process("processed", "")
		w.round(time.Hour)
		if a, b := w.read(first.ID), w.read(second.ID); a.Status != domain.PostStatusPublished || b.Status != domain.PostStatusPublished || a.ExternalPostID == b.ExternalPostID || len(w.Videos()) != 2 {
			t.Fatalf("%s\n%s\n%d videos", w.state(first.ID), w.state(second.ID), len(w.Videos()))
		}
	})
}

// YouTube never lists the video: a person decides, and "Đăng lại" is the only way to a second one.
func TestYouTubeVideoThatIsNeverListed(t *testing.T) {
	lost := func(t *testing.T, w *youtubeWorld) *domain.Post {
		w.Hide(true)
		post := w.video(nil)
		for range 7 {
			w.round(4 * time.Hour)
		}
		w.wantPost(post.ID, domain.PostStatusFailed, domain.NotConfirmedMessage, noticeUnknown)
		return post
	}
	t.Run("asked again, still not listed, then it is", func(t *testing.T) {
		onYouTube(t, func(t *testing.T, w *youtubeWorld) {
			post := lost(t, w)
			w.person(post.ID, false)
			w.round(0)
			w.wantPost(post.ID, domain.PostStatusFailed, domain.NotConfirmedMessage, noticeUnknown, noticeUnknown)
			if len(w.Videos()) != 1 {
				t.Fatalf("%d videos", len(w.Videos()))
			}
			w.Hide(false)
			w.Process("processed", "")
			w.person(post.ID, false)
			w.round(0)
			w.wantOut(post.ID, noticeUnknown, noticeUnknown, noticePublished)
		})
	})
	t.Run("sent again", func(t *testing.T) {
		onYouTube(t, func(t *testing.T, w *youtubeWorld) {
			post := lost(t, w)
			w.person(post.ID, true)
			w.round(0)
			w.Hide(false)
			w.Process("processed", "")
			w.round(time.Hour)
			if got := w.read(post.ID); got.Status != domain.PostStatusPublished || got.ExternalPostID != "video000002" || len(w.Videos()) != 2 {
				t.Fatalf("%s, %d videos", w.state(post.ID), len(w.Videos()))
			}
			calls := w.Calls()
			if at := slices.Index(calls[3:], "START"); at < 1 || calls[3+at-1] != "CHANNEL" || calls[3+at-2] != "STATUS" { // it was asked about first
				t.Fatalf("calls %q", calls)
			}
		})
	})
	t.Run("sent again, and it was there", func(t *testing.T) {
		onYouTube(t, func(t *testing.T, w *youtubeWorld) {
			post := lost(t, w)
			w.Hide(false)
			w.Process("processed", "")
			w.person(post.ID, true)
			w.round(0)
			w.wantOut(post.ID, noticeUnknown, noticePublished)
		})
	})
}

// YouTube has the whole file and does not name the video yet: PostPilot asks on, and nobody has to do anything. After 24
// hours a person decides.
func TestYouTubeVideoWithoutAName(t *testing.T) {
	unnamed := func(string, int) *youtubetest.Fault { return &youtubetest.Fault{Unnamed: true} }
	t.Run("named after some hours", func(t *testing.T) {
		onYouTube(t, func(t *testing.T, w *youtubeWorld) {
			w.Break(unnamed)
			post := w.video(nil)
			for range 4 {
				w.round(time.Hour)
				w.wantPost(post.ID, domain.PostStatusAwaitingPlatform, "")
			}
			w.Break(nil)
			w.Process("processed", "")
			w.round(time.Hour)
			w.round(time.Hour)
			w.wantOut(post.ID, noticePublished)
			w.wantCalls("CHANNEL", "START", "SEND", "ASK", "STATUS")
		})
	})
	t.Run("never named, then sent again", func(t *testing.T) {
		onYouTube(t, func(t *testing.T, w *youtubeWorld) {
			w.Break(unnamed)
			post := w.video(nil)
			for range 7 {
				w.round(4 * time.Hour)
			}
			w.wantPost(post.ID, domain.PostStatusFailed, domain.NotConfirmedMessage, noticeUnknown)
			w.person(post.ID, false)
			w.round(0)
			w.wantPost(post.ID, domain.PostStatusFailed, domain.NotConfirmedMessage, noticeUnknown, noticeUnknown)
			w.wantCalls("CHANNEL", "START", "SEND", "ASK")

			w.person(post.ID, true)
			w.round(0)
			w.wantCalls("CHANNEL", "START", "SEND", "ASK", "CHANNEL", "START", "SEND", "ASK") // it was asked about first
			w.Break(nil)
			w.Process("processed", "")
			w.round(time.Hour)
			w.round(time.Hour)
			if got := w.read(post.ID); got.Status != domain.PostStatusPublished || got.ExternalPostID != "video000002" || len(w.Videos()) != 2 {
				t.Fatalf("%s, %d videos", w.state(post.ID), len(w.Videos()))
			}
		})
	})
}

// Half of the file arrives, and then YouTube refuses to go on until no attempt is left. "Kiểm tra lại" sends nothing, also
// when YouTube would take the rest by now: only "Đăng lại" does, and it goes on with the same upload.
func TestYouTubeUploadThatStaysUnfinished(t *testing.T) {
	const half, message = 20_000, "outcome unknown: not confirmed: Kênh thiếu quyền, cần kết nối lại YouTube (youtube: ask about the upload: HTTP 403 forbidden)"
	onYouTube(t, func(t *testing.T, w *youtubeWorld) {
		w.Break(func(call string, n int) *youtubetest.Fault {
			switch call {
			case "SEND":
				return &youtubetest.Fault{Keep: true, CutAt: half}
			case "ASK":
				return youtubetest.Refusal(403, "forbidden")
			}
			return nil
		})
		post := w.video(nil)
		for range 5 {
			w.round(time.Hour)
		}
		w.wantPost(post.ID, domain.PostStatusFailed, message, noticeUnknown)
		w.wantCalls("CHANNEL", "START", "SEND", "ASK")
		w.Break(nil)

		w.person(post.ID, false)
		w.round(0)
		w.wantPost(post.ID, domain.PostStatusFailed, message, noticeUnknown, noticeUnknown)
		if last := w.site.texts[1]; !strings.Contains(last, "\nLý do: YouTube chưa nhận đủ video\n") || len(w.Videos()) != 0 {
			t.Fatalf("%d videos, the operators read %q", len(w.Videos()), last)
		}
		w.wantCalls("CHANNEL", "START", "SEND", "ASK")

		w.person(post.ID, true)
		w.round(0)
		w.Process("processed", "")
		w.round(time.Hour)
		w.wantOut(post.ID, noticeUnknown, noticeUnknown, noticePublished)
		w.wantCalls("CHANNEL", "START", "SEND", "ASK", fmt.Sprintf("SEND %d-49999/50000", half), "STATUS")
	})
}

// The access token ends in the middle of the file: the upload goes on with another one.
func TestYouTubeTokenEndsDuringTheUpload(t *testing.T) {
	onYouTube(t, func(t *testing.T, w *youtubeWorld) {
		w.Break(func(call string, n int) *youtubetest.Fault {
			if call == "SEND" && n == 1 {
				w.Expire()
				return &youtubetest.Fault{Keep: true, CutAt: 30_000}
			}
			return nil
		})
		post := w.video(nil)
		w.round(0)
		w.round(10 * time.Minute)
		w.Process("processed", "")
		w.round(time.Hour)
		w.wantOut(post.ID, noticePublished)
		w.wantCalls("CHANNEL", "START", "SEND", "ASK", "TOKEN", "ASK", "SEND 30000-49999/50000", "STATUS")
	})
}

// Nothing is sent to a channel nobody has connected.
func TestYouTubeAccountOnAnotherChannel(t *testing.T) {
	onYouTube(t, func(t *testing.T, w *youtubeWorld) {
		w.Move("UC-another")
		post := w.video(nil)
		w.round(0)
		w.round(time.Hour)
		w.wantCalls("CHANNEL")
		got := w.read(post.ID)
		if got.Status != domain.PostStatusFailed || got.NextRetryAt != nil || got.Unconfirmed() || w.load(w.page.ID).TokenStatus != domain.TokenStatusExpired {
			t.Fatalf("%s, channel %s", w.state(post.ID), w.load(w.page.ID).TokenStatus)
		}
		if !strings.Contains(strings.Join(w.site.texts, "\n"), "tài khoản đang dùng một Kênh khác, cần kết nối lại YouTube") {
			t.Fatalf("the operators read %q", w.site.texts)
		}
	})
}

// The rest of an upload is only sent from the same file.
func TestYouTubeFileIsExchangedDuringTheUpload(t *testing.T) {
	onYouTube(t, func(t *testing.T, w *youtubeWorld) {
		w.Break(func(call string, n int) *youtubetest.Fault {
			if call == "SEND" && n == 1 {
				w.clips.exchange(time.Time{})
				return &youtubetest.Fault{Keep: true, CutAt: 30_000}
			}
			return nil
		})
		post := w.video(nil)
		w.round(0)
		w.round(time.Hour)
		got := w.wantPost(post.ID, domain.PostStatusFailed, "tệp của bài bị thay trong lúc tải lên (youtube: send the video: the file has changed)", noticeFailed)
		if got.Unconfirmed() || got.NextRetryAt != nil || len(w.Videos()) != 0 {
			t.Fatalf("%s, %d videos", w.state(post.ID), len(w.Videos()))
		}
	})
}

// Random lives: processes that die or cannot store at any call, a network that breaks anywhere, tokens that end.
func TestOneYouTubePostNeverBecomesTwoVideos(t *testing.T) {
	worlds := 60
	if testing.Short() {
		worlds = 10
	}
	ended := map[string]int{}
	onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		for seed := range worlds {
			t.Run(fmt.Sprint(seed), func(t *testing.T) {
				w := newYouTubeWorld(newWorld(t))
				life, network := rand.New(rand.NewSource(int64(seed))), rand.New(rand.NewSource(int64(seed)+1000))
				post := w.video(nil)
				broken := func(rate int) { // so many of ten calls go wrong
					w.Break(func(call string, _ int) *youtubetest.Fault {
						if network.Intn(10) >= rate {
							return nil
						}
						switch kind := network.Intn(5); {
						case kind == 0:
							return &youtubetest.Fault{}
						case kind == 1:
							return &youtubetest.Fault{Status: []int{408, 429, 500, 503}[network.Intn(4)]}
						case kind == 2 && call == "SEND":
							return &youtubetest.Fault{Keep: true, CutAt: network.Intn(40_000)}
						case kind == 3:
							return &youtubetest.Fault{Unnamed: true}
						}
						return &youtubetest.Fault{Mute: true}
					})
				}
				var history []string
				check := func() {
					t.Helper()
					got := w.read(post.ID)
					history = append(history, w.state(post.ID))
					live := w.Live()
					if len(live) > 1 {
						t.Fatalf("%d videos of one post\n%s\n%q", len(live), strings.Join(history, "\n"), w.Calls())
					}
					if len(live) == 1 && !got.HasPublishHandle() && !got.OutcomeUnknown && got.Status != domain.PostStatusPublished {
						t.Fatalf("nobody knows of the video\n%s\n%q", strings.Join(history, "\n"), w.Calls())
					}
				}
				for range 10 {
					w.release()
					broken(life.Intn(11))
					p := w.process(fault{kind: faultKind(life.Intn(int(writeThenDown))), at: life.Intn(25)})
					p.do(t, func() { w.tick(p) })
					if life.Intn(8) == 0 {
						w.Expire()
					}
					if life.Intn(3) == 0 {
						w.Process("processed", "")
					}
					check()
					w.age(time.Duration(life.Intn(40)) * time.Minute)
				}
				w.Break(nil)
				for range 4 {
					w.release()
					w.Process("processed", "")
					w.round(16 * time.Minute)
					check()
				}
				got := w.read(post.ID)
				switch {
				case got.Status == domain.PostStatusPublished && len(w.Live()) == 1 && got.ExternalPostID == w.Live()[0].ID:
				case got.Status == domain.PostStatusFailed && got.NextRetryAt == nil:
				default:
					t.Fatalf("the post does not rest\n%s", strings.Join(history, "\n"))
				}
				ended[got.Status]++
			})
		}
	})
	if ended[domain.PostStatusPublished] < ended[domain.PostStatusFailed] {
		t.Errorf("posts end as %v", ended)
	}
}
