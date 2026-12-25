package publishing

import (
	"net/http"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/platform"
	"github.com/TruongHoang2004/PostPilot/internal/platform/facebook"
	"github.com/TruongHoang2004/PostPilot/internal/platform/tiktok"
	"github.com/TruongHoang2004/PostPilot/internal/platform/youtube"
)

// Posts go through the service with the rules of the real adapters. The tests of the worker write theirs straight into the
// store, so only this one shows that the API lets such posts in, and keeps out what the platform would refuse.
func TestPostsWithTheRealAdapters(t *testing.T) {
	tube, err := youtube.New(youtube.Config{UploadsPerWorkspace: 20, MaxVideoBytes: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	tok, err := tiktok.New("")
	if err != nil {
		t.Fatal(err)
	}
	registry, err := platform.NewRegistry(platform.Deps{Facebook: facebook.NewClient("https://graph.invalid", "v0"), YouTube: tube, TikTok: tok})
	if err != nil {
		t.Fatal(err)
	}
	for platform, c := range map[domain.PlatformType]struct {
		options      domain.PlatformOptions
		stored       string
		link, noFile string // how the platform refuses a link, and a post without its one video
		notAVideo    string
	}{
		domain.PlatformYouTube: {opts("YOUTUBE", `{"title":" Món  ngon ","privacy":"unlisted","made_for_kids":false}`), `{"YOUTUBE":{"title":"Món ngon","privacy":"unlisted","made_for_kids":false}}`,
			"YouTube takes no separate link; put it into the text (channel own)", "YouTube takes exactly one video, without a cover (channel own)", "YouTube takes video files only (channel own)"},
		domain.PlatformTikTok: {nil, `{"TIKTOK":{"mode":"inbox"}}`,
			"TikTok takes no link (channel own)", "TikTok takes exactly one video, without a cover (channel own)", "TikTok takes video files only (channel own)"},
	} {
		svc, store, queue, ctx, _ := newFixture(t, domain.OrgRoleOwner)
		svc.platforms = registry
		channel, err := store.UpsertChannel(ctx, &domain.Channel{Platform: platform, ExternalID: "own", Name: "own", EncryptedAccessToken: "t", TokenStatus: domain.TokenStatusActive, IsActive: true})
		if err != nil {
			t.Fatal(err)
		}
		svc.perms.(fakePerms).roles[channel.ID] = domain.GroupRoleEditor
		const film, other, picture = "https://cdn.example/film.mp4", "https://cdn.example/other.mp4", "https://cdn.example/picture.png"
		for url, kind := range map[string]string{film: "video/mp4", other: "video/mp4", picture: "image/png"} {
			if _, err := store.CreateMediaAsset(ctx, &domain.MediaAsset{StorageKey: url, PublicURL: url, MimeType: kind}); err != nil {
				t.Fatal(err)
			}
		}
		to, at := Targets{ChannelID: channel.ID}, time.Now().Add(240*time.Hour)
		draft := func(urls ...string) Draft {
			return Draft{Content: "hi", MediaType: domain.MediaTypeVideo, MediaURLs: urls, PlatformOptions: c.options, ScheduledAt: at}
		}
		posts := func(r *CreateResult, ferr *Error) ([]*domain.Post, *Error) {
			if ferr != nil {
				return nil, ferr
			}
			return r.Posts, nil
		}
		for way, write := range map[string]func(Draft) ([]*domain.Post, *Error){
			"create": func(d Draft) ([]*domain.Post, *Error) { return posts(svc.Create(ctx, to, d, Options{})) },
			"bulk": func(d Draft) ([]*domain.Post, *Error) {
				got, ferr := svc.CreateBulk(ctx, &BulkRequest{Targets: to, Items: []BulkItem{{Content: d.Content, LinkURL: d.LinkURL, MediaType: d.MediaType, MediaURLs: d.MediaURLs, PlatformOptions: d.PlatformOptions, ScheduledAt: &at}}})
				if ferr != nil {
					return nil, &Error{Status: ferr.Status, Message: ferr.Message[len("items[0]: "):]}
				}
				return got.Posts, nil
			},
			"library": func(d Draft) ([]*domain.Post, *Error) {
				item, ferr := svc.CreateLibraryItem(ctx, LibraryInput{Content: d.Content, LinkURL: d.LinkURL, MediaType: d.MediaType, MediaURLs: d.MediaURLs, PlatformOptions: d.PlatformOptions})
				if ferr != nil {
					t.Fatal(ferr)
				}
				return posts(svc.ScheduleLibraryItem(ctx, item.ID, to, LibrarySchedule{ScheduledAt: at}))
			},
			"edit": func(d Draft) ([]*domain.Post, *Error) {
				before, ferr := svc.Create(ctx, to, draft(film), Options{})
				if ferr != nil {
					t.Fatal(ferr)
				}
				got, ferr := svc.Update(ctx, before.Posts[0].ID, domain.PostPatch{LinkURL: &d.LinkURL, MediaURLs: &d.MediaURLs, PlatformOptions: &d.PlatformOptions})
				if ferr != nil {
					return nil, ferr
				}
				return []*domain.Post{got}, nil
			},
		} {
			t.Run(string(platform)+" "+way, func(t *testing.T) {
				got, ferr := write(draft(film))
				if ferr != nil || len(got) != 1 || optionsText(got[0].PlatformOptions) != c.stored || len(got[0].MediaURLs) != 1 || got[0].MediaURLs[0] != film {
					t.Fatalf("one video: %+v, %v", got, ferr)
				}
				_, ferr = write(draft(film, other))
				wantFail(t, ferr, http.StatusBadRequest, c.noFile)
				_, ferr = write(draft(picture))
				wantFail(t, ferr, http.StatusBadRequest, c.notAVideo)
				linked := draft(film)
				linked.LinkURL = "https://shop.example"
				_, ferr = write(linked)
				wantFail(t, ferr, http.StatusBadRequest, c.link)
			})
		}
		if len(queue.jobs) != 0 {
			t.Errorf("%s: %d jobs", platform, len(queue.jobs))
		}
	}
}
