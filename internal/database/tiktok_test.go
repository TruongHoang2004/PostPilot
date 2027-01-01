package database_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/platform/tiktok"
	"github.com/TruongHoang2004/PostPilot/internal/platform/tiktok/tiktoktest"
)

// Posts on a TikTok account, from the due scan to their end: the real worker and the real adapter on both stores, against
// a server that behaves like TikTok's. Whatever happens, one post never becomes two videos that can both still be posted,
// unless a person has decided it.

const (
	inTikTokInbox     = "📥 Đã gửi vào hộp thư TikTok"
	notPostedInTikTok = "⚠️ Chưa đăng trong app TikTok"
)

type tiktokWorld struct {
	*world
	*tiktoktest.Server
	clips *clips
}

func newTikTokWorld(w *world) *tiktokWorld {
	w.t.Helper()
	server := tiktoktest.New(w.t)
	adapter, err := tiktok.New(server.URL)
	if err != nil {
		w.t.Fatal(err)
	}
	tw := &tiktokWorld{world: w, Server: server, clips: w.linked(adapter, unique("-000"), tiktoktest.AccessToken, tiktoktest.RefreshToken)}
	server.Site(func(path string) ([]byte, bool) { return tw.clips.data, strings.HasPrefix(path, "clip.mp4?x-start=") })
	return tw
}

// video is a due post with the clip, which has moved to another address since it was uploaded.
func (w *tiktokWorld) video(change func(*domain.Post)) *domain.Post {
	w.t.Helper()
	return w.duePost(w.page, func(p *domain.Post) {
		p.Content, p.MediaType, p.MediaURLs = "Chữ ở lại PostPilot", domain.MediaTypeVideo, []string{clipURL}
		p.PlatformOptions = domain.PlatformOptions{domain.PlatformTikTok: json.RawMessage(`{"mode":"inbox"}`)}
		if change != nil {
			change(p)
		}
	})
}

// reviewed is such a post that had to be approved, and was. It is due in a minute.
func (w *tiktokWorld) reviewed() *domain.Post {
	w.t.Helper()
	post := w.video(func(p *domain.Post) {
		p.Status, p.ScheduledAt = domain.PostStatusPendingApproval, time.Now().UTC().Add(time.Minute)
	})
	w.approve(post.ID)
	return post
}

// round lets a healthy worker do everything that is due, d after the last round.
func (w *tiktokWorld) round(d time.Duration) {
	w.t.Helper()
	w.age(d)
	w.Pass(d)
	p := w.healthy()
	p.do(w.t, func() { w.tick(p) })
}

// inbox is a post whose video lies in the inbox, and the operators know.
func (w *tiktokWorld) inbox() *domain.Post {
	w.t.Helper()
	post := w.video(nil)
	w.round(0)
	w.Work()
	w.round(time.Minute)
	return w.wantPost(post.ID, domain.PostStatusAwaitingPlatform, domain.HandedOverMessage, inTikTokInbox)
}

func (w *tiktokWorld) wantCalls(want ...string) {
	w.t.Helper()
	w.wantAsked(w.Calls(), want...)
}

func onTikTok(t *testing.T, test func(t *testing.T, w *tiktokWorld)) {
	t.Helper()
	onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) { test(t, newTikTokWorld(newWorld(t))) })
}

func TestTikTokVideoIsPosted(t *testing.T) {
	for name, tc := range map[string]struct {
		private, moderated bool
		id                 string
	}{
		"for everybody":                         {id: "7400000000000000001"},
		"for the owner only":                    {private: true},
		"for everybody, TikTok still checks it": {moderated: true},
	} {
		t.Run(name, func(t *testing.T) {
			onTikTok(t, func(t *testing.T, w *tiktokWorld) {
				w.Moderating(tc.moderated)
				post := w.video(nil)
				w.round(0)
				w.wantPost(post.ID, domain.PostStatusAwaitingPlatform, "")
				w.wantCalls("INIT")
				w.round(time.Minute)
				w.wantPost(post.ID, domain.PostStatusAwaitingPlatform, "")
				w.Work()
				w.round(time.Minute)
				w.wantPost(post.ID, domain.PostStatusAwaitingPlatform, domain.HandedOverMessage, inTikTokInbox)
				w.round(12 * time.Hour)
				w.PostAll(tc.private)
				w.round(time.Hour)
				got, videos := w.wantPost(post.ID, domain.PostStatusPublished, "", inTikTokInbox, noticePublished), w.Videos()
				if got.ExternalPostID != tc.id || len(videos) != 1 || !strings.HasPrefix(videos[0].URL, "https://now.example/clip.mp4?x-start=") || !bytes.Equal(videos[0].Content, w.clips.data) {
					t.Fatalf("published as %q, TikTok has %d videos, the first from %s", got.ExternalPostID, len(videos), videos[0].URL)
				}
				w.wantCalls("INIT", "STATUS")
				if want := "📥 Đã gửi vào hộp thư TikTok · Kênh A\nMở thông báo trong app TikTok để đăng"; w.site.texts[0] != want || strings.Contains(w.site.texts[1], "http") {
					t.Errorf("the operators read %q", w.site.texts)
				}
				logs, err := w.store.ListPublishLogsByPost(w.ctx, post.ID)
				if err != nil || len(logs) != 2 { // the answers "still waiting" are not kept
					t.Fatalf("%d log entries, %v", len(logs), err)
				}
				for _, l := range logs {
					if l.ErrorCode != 0 || l.HTTPStatus != 200 || strings.Contains(l.ResponseBody, videos[0].ID) {
						t.Errorf("%+v", l)
					}
				}
			})
		})
	}
}

// TikTok fetches the video after PostPilot has looked at the file for the last time. It gets what is stored, not what a
// cache still has; and if somebody writes the file again in that moment, the owner of the account is told to look.
func TestTikTokFetchesTheApprovedFile(t *testing.T) {
	approved := func(w *tiktokWorld) *domain.Post {
		w.t.Helper()
		post := w.reviewed()
		w.round(2 * time.Minute)
		return w.wantPost(post.ID, domain.PostStatusAwaitingPlatform, "")
	}
	const message = "📥 Đã gửi vào hộp thư TikTok · Kênh A\nMở thông báo trong app TikTok để đăng"
	const warned = message + "\n⚠️ Tệp bị thay sau khi duyệt, xem lại video trước khi đăng"
	const out = "✅ Đã đăng · Kênh A\n⚠️ Tệp bị thay sau khi duyệt, xem lại video đã đăng"
	t.Run("a cache has an older one", func(t *testing.T) {
		onTikTok(t, func(t *testing.T, w *tiktokWorld) {
			kept := map[string][]byte{"clip.mp4": w.clips.data}
			w.Site(func(path string) ([]byte, bool) {
				if kept[path] == nil {
					kept[path] = w.clips.data
				}
				return kept[path], true
			})
			w.clips.exchange(time.Now().Add(-time.Hour))
			approved(w)
			w.Work()
			w.round(time.Minute)
			if !bytes.Equal(w.Videos()[0].Content, w.clips.data) || !slices.Equal(w.site.texts, []string{message}) {
				t.Fatalf("TikTok has what the cache had: %v, the operators read %q", bytes.Equal(w.Videos()[0].Content, kept["clip.mp4"]), w.site.texts)
			}
		})
	})
	t.Run("it is written again meanwhile", func(t *testing.T) {
		onTikTok(t, func(t *testing.T, w *tiktokWorld) {
			approved(w)
			w.clips.exchange(time.Now().Add(time.Hour))
			w.Work()
			for range 3 {
				w.round(time.Minute)
			}
			if !slices.Equal(w.site.texts, []string{warned}) {
				t.Fatalf("the operators read %q, want %q", w.site.texts, warned)
			}
		})
	})
	t.Run("it is written again, and the first message gets lost", func(t *testing.T) {
		onTikTok(t, func(t *testing.T, w *tiktokWorld) {
			approved(w)
			w.clips.exchange(time.Now().Add(time.Hour))
			w.Work()
			w.age(time.Minute)
			p := w.process(fault{kind: failUnwritten, name: "Telegram"})
			p.do(t, func() { w.tick(p) })
			if len(w.site.texts) > 0 {
				t.Fatalf("the first message did not get lost: %q", w.site.texts)
			}
			w.round(time.Minute)
			if !slices.Equal(w.site.texts, []string{warned}) {
				t.Fatalf("the operators read %q, want %q", w.site.texts, warned)
			}
		})
	})
	t.Run("it is written again, and there is no Telegram", func(t *testing.T) {
		onTikTok(t, func(t *testing.T, w *tiktokWorld) {
			post := approved(w)
			w.quiet = true
			w.clips.exchange(time.Now().Add(time.Hour))
			w.Work()
			w.round(time.Minute)
			if logs := w.logs.String(); !strings.Contains(logs, `may have fetched either one" post_id=`+post.ID) {
				t.Fatalf("the log of the worker does not name it: %s", logs)
			}
		})
	})
	t.Run("it is written again, and its owner is faster than the next question", func(t *testing.T) {
		onTikTok(t, func(t *testing.T, w *tiktokWorld) {
			post := approved(w)
			w.clips.exchange(time.Now().Add(time.Hour))
			w.Work()
			w.PostAll(false)
			w.round(time.Minute)
			w.wantPost(post.ID, domain.PostStatusPublished, "", noticePublished)
			if !slices.Equal(w.site.texts, []string{out}) {
				t.Fatalf("the operators read %q, want %q", w.site.texts, out)
			}
		})
	})
	// A run can find the post out too, and nobody may have been told before.
	t.Run("it is written again, and a person asks after a day without an answer", func(t *testing.T) {
		onTikTok(t, func(t *testing.T, w *tiktokWorld) {
			post := approved(w)
			w.clips.exchange(time.Now().Add(time.Hour))
			w.Work()
			w.round(25 * time.Hour)
			w.PostAll(false)
			w.person(post.ID, false)
			w.wantPost(post.ID, domain.PostStatusPublished, "", notPostedInTikTok, noticePublished)
			if got := w.site.texts[1]; got != out {
				t.Fatalf("the operators read %q, want %q", got, out)
			}
		})
	})
	t.Run("it is written again, and the worker has died right after the start", func(t *testing.T) {
		onTikTok(t, func(t *testing.T, w *tiktokWorld) {
			post := w.reviewed()
			w.age(2 * time.Minute)
			w.Pass(2 * time.Minute)
			p := w.process(fault{kind: dieBefore, name: "MarkPostAwaiting"})
			p.do(t, func() { w.tick(p) })
			w.wantCalls("INIT")
			w.clips.exchange(time.Now().Add(time.Hour))
			w.Work()
			w.PostAll(false)
			w.release()
			for range 3 {
				w.round(6 * time.Minute)
			}
			w.wantPost(post.ID, domain.PostStatusPublished, "", noticePublished)
			if !slices.Equal(w.site.texts, []string{out}) {
				t.Fatalf("the operators read %q, want %q", w.site.texts, out)
			}
		})
	})
	t.Run("it is written again once TikTok has it", func(t *testing.T) {
		onTikTok(t, func(t *testing.T, w *tiktokWorld) {
			approved(w)
			w.Work()
			w.round(time.Minute)
			w.clips.exchange(time.Now().Add(time.Hour))
			w.PostAll(false)
			w.round(time.Minute)
			if want := []string{message, "✅ Đã đăng · Kênh A"}; !slices.Equal(w.site.texts, want) {
				t.Fatalf("the operators read %q, want %q", w.site.texts, want)
			}
		})
	})
}

// watched is a storage that calls a function first whenever the worker looks at a file.
type watched struct {
	domain.MediaSource
	first func(context.Context) error
}

func (s watched) Stat(ctx context.Context, key string) (domain.MediaInfo, error) {
	if err := s.first(ctx); err != nil {
		return domain.MediaInfo{}, err
	}
	return s.MediaSource.Stat(ctx, key)
}

// The second look at the file comes before the post is noted and told, and it does not take long.
func TestSecondLookAtTheFileOfTikTok(t *testing.T) {
	arrived := func(w *tiktokWorld, post *domain.Post) *domain.Post {
		w.t.Helper()
		w.round(2 * time.Minute)
		w.Work()
		return w.wantPost(post.ID, domain.PostStatusAwaitingPlatform, "")
	}
	t.Run("cancelled meanwhile", func(t *testing.T) {
		onTikTok(t, func(t *testing.T, w *tiktokWorld) {
			post := arrived(w, w.reviewed())
			w.files = watched{w.clips, func(context.Context) error {
				return w.store.CancelAwaitingPost(w.ctx, post.ID, post.PublishRun)
			}}
			w.round(time.Minute)
			w.wantPost(post.ID, domain.PostStatusCancelled, "")
		})
	})
	t.Run("the storage does not answer", func(t *testing.T) {
		onTikTok(t, func(t *testing.T, w *tiktokWorld) {
			post := arrived(w, w.reviewed())
			w.files = watched{w.clips, func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }}
			for range 2 { // the message is sent once
				w.round(time.Minute)
				w.wantPost(post.ID, domain.PostStatusAwaitingPlatform, domain.HandedOverMessage, inTikTokInbox)
			}
			if strings.Contains(w.site.texts[0], "⚠️") {
				t.Fatalf("nobody knows of an exchanged file, and the operators read %q", w.site.texts[0])
			}
		})
	})
	t.Run("nobody had to approve the post", func(t *testing.T) {
		onTikTok(t, func(t *testing.T, w *tiktokWorld) {
			post := arrived(w, w.video(nil))
			w.files = watched{w.clips, func(context.Context) error {
				t.Error("the worker looked at the file")
				return nil
			}}
			w.round(time.Minute)
			w.wantPost(post.ID, domain.PostStatusAwaitingPlatform, domain.HandedOverMessage, inTikTokInbox)
		})
	})
}

// TikTok fetches the video itself, some time after it has taken it on. A video it could not fetch is sent again.
func TestTikTokCannotFetchTheVideo(t *testing.T) {
	const message = "TikTok không tải được video từ PostPilot (tiktok: ask about the video: FAILED video_pull_failed)"
	t.Run("once", func(t *testing.T) {
		onTikTok(t, func(t *testing.T, w *tiktokWorld) {
			there := false
			w.Site(func(string) ([]byte, bool) { return w.clips.data, there })
			post := w.video(nil)
			w.round(0)
			w.Work()
			w.round(time.Minute)
			if got := w.wantPost(post.ID, domain.PostStatusFailed, message); got.HasPublishHandle() || got.Unconfirmed() || got.NextRetryAt == nil {
				t.Fatal(w.state(post.ID))
			}
			there = true
			w.round(6 * time.Minute)
			w.Work()
			w.round(time.Minute)
			w.PostAll(false)
			w.round(time.Minute)
			got := w.wantPost(post.ID, domain.PostStatusPublished, "", inTikTokInbox, noticePublished)
			if live := w.Live(); len(live) != 1 || len(w.Videos()) != 2 || got.ExternalPostID != fmt.Sprint(live[0].PostID) {
				t.Fatalf("published as %q, %d of %d videos are there", got.ExternalPostID, len(live), len(w.Videos()))
			}
			if first, second := w.Videos()[0].URL, w.Videos()[1].URL; first == second {
				t.Errorf("both starts named %s, so a cache could have an older file", first)
			}
		})
	})
	t.Run("never", func(t *testing.T) {
		onTikTok(t, func(t *testing.T, w *tiktokWorld) {
			w.Site(func(string) ([]byte, bool) { return nil, false })
			post := w.video(nil)
			for range 8 {
				w.round(16 * time.Minute)
				w.Work()
			}
			got := w.wantPost(post.ID, domain.PostStatusFailed, message, noticeFailed)
			if got.NextRetryAt != nil || got.Unconfirmed() || len(w.Videos()) != 3 || !strings.Contains(w.site.texts[0], "Khâu: Kiểm tra trạng thái trên TikTok\nLý do: TikTok không tải được video từ PostPilot\n") {
				t.Fatalf("%s, %d videos, the operators read %q", w.state(post.ID), len(w.Videos()), w.site.texts)
			}
		})
	})
}

// TikTok has taken the video, and its name for it is lost: only a person can find out what became of it.
func TestTikTokVideoWithoutAName(t *testing.T) {
	for name, answer := range map[string]*tiktoktest.Fault{
		"no answer":           {Done: true},
		"trouble at TikTok":   {Done: true, Status: 500, Body: `{"error":{"code":"internal_error"}}`},
		"a word nobody knows": {Done: true, Status: 400, Body: `{"error":{"code":"please_wait"}}`},
		"an empty answer":     {Done: true, Status: 200, Body: `{}`},
		"":                    nil, // PostPilot cannot store it
	} {
		t.Run(name, func(t *testing.T) {
			onTikTok(t, func(t *testing.T, w *tiktokWorld) {
				w.Break(func(call string, n int) *tiktoktest.Fault {
					if call == "INIT" && n == 1 {
						return answer
					}
					return nil
				})
				post, a := w.video(nil), w.healthy()
				if answer == nil {
					a = w.process(fault{kind: failUnwritten, name: "SavePublishHandle"})
				}
				a.do(t, func() { w.tick(a) })
				w.Work()
				for range 8 {
					w.round(4 * time.Hour)
				}
				if got := w.read(post.ID); got.Status != domain.PostStatusFailed || !got.OutcomeUnknown || got.HasPublishHandle() || got.NextRetryAt != nil || got.CanEdit() || !slices.Equal(w.site.notices, []string{noticeUnknown}) {
					t.Fatalf("%s, notices %q", w.state(post.ID), w.site.notices)
				}
				w.wantCalls("INIT")
				// The person has not found it.
				w.person(post.ID, true)
				w.round(0)
				w.Work()
				w.round(time.Minute)
				w.PostAll(false)
				w.round(time.Minute)
				if got := w.read(post.ID); got.Status != domain.PostStatusPublished || got.ExternalPostID != "7400000000000000002" || len(w.Videos()) != 2 {
					t.Fatalf("%s, %d videos", w.state(post.ID), len(w.Videos()))
				}
			})
		})
	}
}

// Five videos lie in the inbox. The sixth waits until the owner of the account has posted some.
func TestTikTokInboxIsFull(t *testing.T) {
	onTikTok(t, func(t *testing.T, w *tiktokWorld) {
		var posts []*domain.Post
		for range 6 {
			posts = append(posts, w.video(nil))
		}
		w.round(0)
		waiting := slices.DeleteFunc(slices.Clone(posts), func(p *domain.Post) bool { return w.read(p.ID).WaitingUntil() == nil })
		if len(waiting) != 1 || len(w.Live()) != 5 {
			t.Fatalf("%d posts wait, TikTok has %d videos", len(waiting), len(w.Live()))
		}
		got := w.read(waiting[0].ID)
		if until := time.Until(*got.WaitingUntil()); (until-time.Hour).Abs() > time.Minute || got.RetryCount != 0 || got.LastErrorMessage != "đã có 5 video chờ đăng trong app TikTok (tiktok: send the video: HTTP 403 spam_risk_too_many_pending_share)" {
			t.Fatalf("waits for %s: %s %q", until, w.state(got.ID), got.LastErrorMessage)
		}
		w.Work()
		w.round(10 * time.Minute)
		w.PostAll(false)
		w.release() // the hour is over
		w.round(time.Hour)
		w.Work()
		w.round(10 * time.Minute)
		w.PostAll(false)
		w.round(10 * time.Minute)
		ids := map[string]bool{}
		for _, post := range posts {
			if got := w.read(post.ID); got.Status != domain.PostStatusPublished {
				t.Fatal(w.state(post.ID))
			} else {
				ids[got.ExternalPostID] = true
			}
		}
		if len(ids) != 6 || len(w.Videos()) != 6 {
			t.Fatalf("%d posts, %d videos", len(ids), len(w.Videos()))
		}
	})
}

// Nobody opens the app for a day: a person decides, and "Gửi lại" is the only way to a second video.
func TestTikTokVideoThatNobodyPosts(t *testing.T) {
	left := func(t *testing.T, w *tiktokWorld) *domain.Post {
		t.Helper()
		post := w.inbox()
		for range 7 {
			w.round(4 * time.Hour)
		}
		got := w.wantPost(post.ID, domain.PostStatusFailed, domain.NotPostedMessage, inTikTokInbox, notPostedInTikTok)
		if got.PublicationState() != domain.PublicationNotPosted || got.NextRetryAt != nil || got.CanEdit() {
			t.Fatal(w.state(post.ID))
		}
		if want := "⚠️ Chưa đăng trong app TikTok · Kênh A\nLý do: video nằm trong hộp thư TikTok hơn 24 giờ"; !strings.HasPrefix(w.site.texts[1], want) {
			t.Fatalf("the operators read %q", w.site.texts[1])
		}
		w.wantCalls("INIT", "STATUS")
		return post
	}
	t.Run("asked again, still there, then posted", func(t *testing.T) {
		onTikTok(t, func(t *testing.T, w *tiktokWorld) {
			post := left(t, w)
			w.person(post.ID, false)
			w.round(0)
			w.wantPost(post.ID, domain.PostStatusFailed, domain.NotPostedMessage, inTikTokInbox, notPostedInTikTok, notPostedInTikTok)
			w.PostAll(false)
			w.person(post.ID, false)
			w.round(0)
			w.wantPost(post.ID, domain.PostStatusPublished, "", inTikTokInbox, notPostedInTikTok, notPostedInTikTok, noticePublished)
			w.wantCalls("INIT", "STATUS")
		})
	})
	t.Run("sent again", func(t *testing.T) {
		onTikTok(t, func(t *testing.T, w *tiktokWorld) {
			post := left(t, w)
			w.person(post.ID, true)
			w.round(0)
			w.Work()
			w.round(time.Minute)
			w.wantPost(post.ID, domain.PostStatusAwaitingPlatform, domain.HandedOverMessage, inTikTokInbox, notPostedInTikTok, inTikTokInbox)
			w.wantCalls("INIT", "STATUS", "INIT", "STATUS")
			if len(w.Live()) != 2 {
				t.Fatalf("%d videos", len(w.Live()))
			}
		})
	})
	t.Run("sent again, and it was posted", func(t *testing.T) {
		onTikTok(t, func(t *testing.T, w *tiktokWorld) {
			post := left(t, w)
			w.PostAll(false)
			w.person(post.ID, true)
			w.round(0)
			w.wantPost(post.ID, domain.PostStatusPublished, "", inTikTokInbox, notPostedInTikTok, noticePublished)
			w.wantCalls("INIT", "STATUS")
		})
	})
}

func TestTikTokOwnerThrowsTheVideoAway(t *testing.T) {
	onTikTok(t, func(t *testing.T, w *tiktokWorld) {
		post := w.inbox()
		w.Discard()
		w.round(time.Hour)
		got := w.wantPost(post.ID, domain.PostStatusFailed, "đã huỷ trong app TikTok (tiktok: ask about the video: FAILED publish_cancelled)", inTikTokInbox, noticeFailed)
		if got.Unconfirmed() || got.NextRetryAt != nil {
			t.Fatal(w.state(post.ID))
		}
		w.round(24 * time.Hour)
		w.wantCalls("INIT", "STATUS")
		w.person(post.ID, false) // "Đăng ngay": another video
		w.round(0)
		w.Work()
		w.round(time.Minute)
		if len(w.Live()) != 1 || w.read(post.ID).PublicationState() != domain.PublicationHandedOver {
			t.Fatalf("%s, %d videos", w.state(post.ID), len(w.Live()))
		}
	})
}

// TikTok does not know the video any more, so nobody can say whether it was posted.
func TestTikTokForgetsTheVideo(t *testing.T) {
	onTikTok(t, func(t *testing.T, w *tiktokWorld) {
		post := w.inbox()
		w.Forget()
		w.round(time.Hour)
		w.round(24 * time.Hour)
		got := w.read(post.ID)
		if got.Status != domain.PostStatusFailed || !got.Unconfirmed() || got.NextRetryAt != nil || got.CanEdit() || !slices.Equal(w.site.notices, []string{inTikTokInbox, noticeUnknown}) {
			t.Fatalf("%s, notices %q", w.state(post.ID), w.site.notices)
		}
		if len(w.Videos()) != 1 {
			t.Fatalf("%d videos", len(w.Videos()))
		}
	})
}

// An access token lives for two hours, and every new one comes with another refresh token.
func TestTikTokTokensEnd(t *testing.T) {
	onTikTok(t, func(t *testing.T, w *tiktokWorld) {
		w.Expire()
		post := w.video(nil)
		w.round(0)
		w.round(2 * time.Minute)
		w.wantCalls("INIT", "TOKEN", "INIT")
		w.Work()
		for range 3 {
			w.Expire()
			w.round(time.Hour)
			w.round(time.Hour)
		}
		w.wantPost(post.ID, domain.PostStatusAwaitingPlatform, domain.HandedOverMessage, inTikTokInbox)
		w.PostAll(false)
		w.round(time.Hour)
		w.wantPost(post.ID, domain.PostStatusPublished, "", inTikTokInbox, noticePublished)
		if n := strings.Count(strings.Join(w.Calls(), " "), "TOKEN"); n != 4 || len(w.Videos()) != 1 {
			t.Fatalf("%d refreshes, %d videos", n, len(w.Videos()))
		}
	})
}

// Random lives: processes that die or cannot store at any call, a network that breaks anywhere, tokens that end, an owner
// who posts or throws away, and people who press "Kiểm tra lại" and "Gửi lại".
func TestOneTikTokPostNeverBecomesTwoVideos(t *testing.T) {
	worlds := 60
	if testing.Short() {
		worlds = 10
	}
	ended := map[string]int{}
	onBothWorlds(t, func(t *testing.T, newWorld func(*testing.T) *world) {
		for seed := range worlds {
			t.Run(fmt.Sprint(seed), func(t *testing.T) {
				w := newTikTokWorld(newWorld(t))
				life, network := rand.New(rand.NewSource(int64(seed))), rand.New(rand.NewSource(int64(seed)+1000))
				post := w.reviewed() // so the worker looks at the file again
				w.age(2 * time.Minute)
				broken := func(rate int) { // so many of ten calls go wrong
					w.Break(func(call string, _ int) *tiktoktest.Fault {
						if network.Intn(10) >= rate || call == "INIT" && network.Intn(3) > 0 { // most of these end the life
							return nil
						}
						switch network.Intn(4) {
						case 0:
							return tiktoktest.Refusal(429, "rate_limit_exceeded")
						case 1:
							return &tiktoktest.Fault{Status: []int{408, 500, 503}[network.Intn(3)], Done: network.Intn(2) == 0}
						case 2:
							return &tiktoktest.Fault{Done: true}
						}
						return &tiktoktest.Fault{}
					})
				}
				var history []string
				again := 0 // so often somebody has pressed "Gửi lại"
				check := func() {
					t.Helper()
					got, live := w.read(post.ID), w.Live()
					history = append(history, w.state(post.ID))
					if len(live) > 1+again {
						t.Fatalf("%d videos of one post, sent again %d times\n%s\n%q", len(live), again, strings.Join(history, "\n"), w.Calls())
					}
					if len(live) == 1 && !got.HasPublishHandle() && !got.OutcomeUnknown && got.Status != domain.PostStatusPublished && got.Status != domain.PostStatusProcessing {
						t.Fatalf("nobody knows of the video\n%s\n%q", strings.Join(history, "\n"), w.Calls())
					}
				}
				for range 12 {
					w.release()
					broken(life.Intn(8))
					switch got := w.read(post.ID); {
					case got.Status != domain.PostStatusFailed || life.Intn(3) > 0:
					case got.Unconfirmed() && life.Intn(3) == 0:
						w.person(post.ID, true)
						again++
						history = append(history, "Gửi lại")
					case got.HasPublishHandle() || !got.OutcomeUnknown:
						w.person(post.ID, false)
						history = append(history, "Kiểm tra lại, Đăng ngay")
					}
					p := w.process(fault{kind: faultKind(life.Intn(int(writeThenDown))), at: life.Intn(25)})
					p.do(t, func() { w.tick(p) })
					switch life.Intn(12) {
					case 0, 1:
						w.Expire()
					case 2, 3, 4, 5:
						w.Work()
					case 6:
						w.PostAll(life.Intn(2) == 0)
					case 7:
						w.Discard()
					case 8:
						w.Fail("internal")
					}
					check()
					d := time.Duration(life.Intn(300)) * time.Minute
					w.age(d)
					w.Pass(d)
				}
				w.Break(nil)
				for _, d := range []time.Duration{16 * time.Minute, 16 * time.Minute, 16 * time.Minute, 16 * time.Minute, 24 * time.Hour} { // the last one for an account that is not connected any more
					w.release()
					w.round(d)
					w.Work()
					w.PostAll(false)
					check()
				}
				got := w.read(post.ID)
				switch {
				case got.Status == domain.PostStatusPublished && len(w.Live()) >= 1:
				case got.Status == domain.PostStatusFailed && got.NextRetryAt == nil:
				default:
					t.Fatalf("the post does not rest\n%s", strings.Join(history, "\n"))
				}
				ended[got.Status]++
			})
		}
	})
	if ended[domain.PostStatusPublished] < worlds/4 || ended[domain.PostStatusFailed] < worlds/4 {
		t.Errorf("posts end as %v", ended)
	}
}

// cleanups remembers the posts whose media cleanup was scheduled.
type cleanups struct {
	mu    sync.Mutex
	posts []string
}

func (c *cleanups) Schedule(_ context.Context, postID string, _ func(context.Context) (string, error)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.posts = append(c.posts, postID)
}

func (c *cleanups) scheduled() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.posts)
}

// The media of a TikTok post is cleaned up once the owner has posted the video and PostPilot has learnt it by asking,
// never while the video waits in the inbox, and never for a video that nobody posts.
func TestTikTokMediaIsCleanedUpWhenThePostComesOut(t *testing.T) {
	t.Run("posted", func(t *testing.T) {
		onTikTok(t, func(t *testing.T, w *tiktokWorld) {
			done := &cleanups{}
			w.cleaner = done
			post := w.inbox()
			w.round(12 * time.Hour)
			if got := done.scheduled(); len(got) != 0 {
				t.Fatalf("cleanup scheduled for %q while the video waits in the inbox", got)
			}
			w.PostAll(false)
			w.round(time.Hour)
			w.wantPost(post.ID, domain.PostStatusPublished, "", inTikTokInbox, noticePublished)
			if got := done.scheduled(); !slices.Equal(got, []string{post.ID}) {
				t.Fatalf("cleanup scheduled for %q, want only the published post", got)
			}
			w.round(time.Hour)
			if got := done.scheduled(); len(got) != 1 {
				t.Fatalf("cleanup scheduled %d times", len(got))
			}
		})
	})
	t.Run("never posted", func(t *testing.T) {
		onTikTok(t, func(t *testing.T, w *tiktokWorld) {
			done := &cleanups{}
			w.cleaner = done
			post := w.inbox()
			w.round(25 * time.Hour)
			if got, err := w.store.GetPostByID(w.ctx, post.ID); err != nil || got.Status != domain.PostStatusFailed {
				t.Fatalf("post %+v, %v; want FAILED after a day in the inbox", got, err)
			}
			if got := done.scheduled(); len(got) != 0 {
				t.Fatalf("cleanup scheduled for %q although nothing was published", got)
			}
		})
	})
}
