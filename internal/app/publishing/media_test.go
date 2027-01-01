package publishing

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/database"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

type mediaLookupFails struct{ database.Store }

func (mediaLookupFails) FindMediaAssets(context.Context, []string) ([]domain.MediaAsset, error) {
	return nil, errors.New("db down")
}

// A platform with OwnMediaOnly takes files of the workspace only, on every way a post is written.
func TestOwnMediaOnly(t *testing.T) {
	svc, store, queue, ctx, _, video, _ := platformFixture(t, domain.OrgRoleOwner)
	clips, err := store.UpsertChannel(ctx, &domain.Channel{Platform: "CLIPPLAT", ExternalID: "own", Name: "own", EncryptedAccessToken: "t", TokenStatus: domain.TokenStatusActive, IsActive: true})
	if err != nil {
		t.Fatal(err)
	}
	svc.perms.(fakePerms).roles[clips.ID] = domain.GroupRoleEditor
	const mine, theirs = "https://cdn.example/uploads/mine.mp4", "https://cdn.example/uploads/theirs.mp4"
	stranger := domain.WithTenantContext(context.Background(), &domain.TenantContext{OrganizationID: "11111111-1111-4111-8111-111111111111"})
	for url, owner := range map[string]context.Context{mine: ctx, theirs: stranger} {
		if _, err := store.CreateMediaAsset(owner, &domain.MediaAsset{StorageKey: url, PublicURL: url, MimeType: "video/mp4"}); err != nil {
			t.Fatal(err)
		}
	}
	const refused = "ClipPlat only takes files uploaded to PostPilot (channel own)"
	at := svc.now().Add(time.Hour)
	item := func(urls []string) *domain.LibraryItem {
		it, err := store.CreateLibraryItem(ctx, &domain.LibraryItem{Title: "t", Content: "hi", MediaType: domain.MediaTypeVideo, MediaURLs: urls})
		if err != nil {
			t.Fatal(err)
		}
		return it
	}
	stored, ferr := svc.Create(ctx, Targets{ChannelID: clips.ID}, Draft{Content: "hi", MediaType: "VIDEO", MediaURLs: []string{mine}, ScheduledAt: at}, Options{})
	if ferr != nil {
		t.Fatal(ferr)
	}
	ways := map[string]func(urls []string, channels ...string) *Error{
		"create": func(urls []string, channels ...string) *Error {
			_, ferr := svc.Create(ctx, Targets{ChannelIDs: channels}, Draft{Content: "hi", MediaType: "VIDEO", MediaURLs: urls, ScheduledAt: at}, Options{})
			return ferr
		},
		"bulk": func(urls []string, channels ...string) *Error {
			_, ferr := svc.CreateBulk(ctx, &BulkRequest{Targets: Targets{ChannelIDs: channels}, Items: []BulkItem{{Content: "hi", MediaType: "VIDEO", MediaURLs: urls, ScheduledAt: &at}}})
			if ferr != nil && len(ferr.Message) > 10 {
				ferr.Message = ferr.Message[len("items[0]: "):]
			}
			return ferr
		},
		"library": func(urls []string, channels ...string) *Error {
			_, ferr := svc.ScheduleLibraryItem(ctx, item(urls).ID, Targets{ChannelIDs: channels}, LibrarySchedule{ScheduledAt: at})
			return ferr
		},
	}
	count := func() int { posts, _ := store.QueryPosts(ctx, domain.PostQuery{}); return len(posts) }
	for name, write := range ways {
		t.Run(name, func(t *testing.T) {
			before := count()
			for _, urls := range [][]string{{theirs}, {"https://elsewhere.example/a.mp4"}, {mine + "?v=1"}, {mine, theirs}} {
				wantFail(t, write(urls, clips.ID), http.StatusBadRequest, refused)
				wantFail(t, write(urls, video, clips.ID), http.StatusBadRequest, refused) // one bad target of several
			}
			if count() != before || len(queue.jobs) != 0 {
				t.Fatalf("%d posts, %d jobs were written", count()-before, len(queue.jobs))
			}
			if ferr := write([]string{theirs}, video); ferr != nil {
				t.Fatalf("other platforms take any URL: %v", ferr)
			}
			if ferr := write([]string{mine}, clips.ID, video); ferr != nil {
				t.Fatal(ferr)
			}
		})
	}
	t.Run("edit", func(t *testing.T) {
		post, foreign, text := stored.Posts[0].ID, []string{theirs}, "new"
		_, ferr := svc.Update(ctx, post, domain.PostPatch{MediaURLs: &foreign})
		wantFail(t, ferr, http.StatusBadRequest, refused)
		if _, ferr := svc.Update(ctx, post, domain.PostPatch{Content: &text}); ferr != nil {
			t.Fatal(ferr)
		}
	})
	t.Run("the database does not answer", func(t *testing.T) {
		svc.WithStore(mediaLookupFails{store})
		wantFail(t, ways["create"]([]string{mine}, clips.ID), http.StatusInternalServerError, "storage error while looking up media files")
	})
}
