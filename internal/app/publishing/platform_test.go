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

// stubCatalog knows Facebook as a text/image platform with comments and TESTPLAT as a video platform without.
type stubCatalog struct{}

func (stubCatalog) Describe(p domain.PlatformType) (domain.PlatformDescriptor, bool) {
	switch domain.NormalizePlatform(p) {
	case domain.PlatformFacebook:
		return domain.PlatformDescriptor{Platform: p, DisplayName: "Facebook", MediaTypes: []string{domain.MediaTypeNone, domain.MediaTypeImage}, Comments: true}, true
	case "TESTPLAT":
		return domain.PlatformDescriptor{Platform: p, DisplayName: "TestPlat", MediaTypes: []string{domain.MediaTypeVideo}}, true
	case "CLIPPLAT":
		return domain.PlatformDescriptor{Platform: p, DisplayName: "ClipPlat", MediaTypes: []string{domain.MediaTypeVideo}, OwnMediaOnly: true}, true
	}
	return domain.PlatformDescriptor{}, false
}

func (stubCatalog) Rules(domain.PlatformType) domain.PostRules { return nil }

func platformFixture(t *testing.T, role domain.OrgRole) (svc *Service, store *database.InMemoryStore, queue *fakeQueue, ctx context.Context, fb, video, unknown string) {
	t.Helper()
	svc, store, queue, ctx, ids := newFixtureN(t, role, 1)
	svc.platforms = stubCatalog{}
	add := func(platform domain.PlatformType, name string) string {
		ch, err := store.UpsertChannel(ctx, &domain.Channel{Platform: platform, ExternalID: name, Name: name, EncryptedAccessToken: "t", TokenStatus: domain.TokenStatusActive, IsActive: true})
		if err != nil {
			t.Fatal(err)
		}
		svc.perms.(fakePerms).roles[ch.ID] = domain.GroupRoleEditor
		return ch.ID
	}
	return svc, store, queue, ctx, ids[0], add("TESTPLAT", "clips"), add(domain.PlatformTikTok, "tok")
}

func wantFail(t *testing.T, err *Error, status int, message string) {
	t.Helper()
	if err == nil || err.Status != status || err.Message != message {
		t.Fatalf("want %d %q, got %+v", status, message, err)
	}
}

func TestCreateRejectsWhatATargetPlatformCannotPublish(t *testing.T) {
	svc, store, queue, ctx, fb, video, unknown := platformFixture(t, domain.OrgRoleOwner)
	group, err := store.CreateChannelGroup(ctx, &domain.ChannelGroup{Name: "all"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetChannelGroupChannels(ctx, domain.DefaultOrganizationID, group.ID, []string{fb, video}); err != nil {
		t.Fatal(err)
	}
	text := Draft{Content: "hi"}
	clip := Draft{Content: "hi", MediaType: "video", MediaURLs: []string{"https://x/a.mp4"}}
	withComment := clip
	withComment.Comments = []domain.CommentDraft{{Content: "first"}}
	const noText = "TestPlat does not support media_type NONE (channel clips)"
	for name, tc := range map[string]struct {
		targets Targets
		draft   Draft
		want    string
	}{
		"single":             {Targets{ChannelID: video}, text, noText},
		"fan-out":            {Targets{ChannelIDs: []string{fb, video}}, text, noText},
		"group":              {Targets{ChannelGroupID: group.ID}, text, noText},
		"unregistered":       {Targets{ChannelIDs: []string{fb, unknown}}, text, "platform TIKTOK is not supported (channel tok)"},
		"first in order":     {Targets{ChannelIDs: []string{unknown, video}}, text, "platform TIKTOK is not supported (channel tok)"},
		"inferred link":      {Targets{ChannelID: fb}, Draft{Content: "hi", LinkURL: "https://x"}, "Facebook does not support media_type LINK (channel svc-a)"},
		"comments":           {Targets{ChannelID: video}, withComment, "TestPlat does not support comments (channel clips)"},
		"media before notes": {Targets{ChannelID: video}, Draft{Content: "hi", Comments: withComment.Comments}, noText},
	} {
		t.Run(name, func(t *testing.T) {
			_, ferr := svc.Create(ctx, tc.targets, tc.draft, Options{PublishNow: true})
			wantFail(t, ferr, http.StatusBadRequest, tc.want)
		})
	}
	if posts, _ := store.QueryPosts(ctx, domain.PostQuery{}); len(posts) != 0 || len(queue.jobs) != 0 {
		t.Fatalf("a rejected request must write and enqueue nothing: posts=%d jobs=%d", len(posts), len(queue.jobs))
	}
	if _, ferr := svc.Create(ctx, Targets{ChannelID: video}, clip, Options{}); ferr != nil {
		t.Fatalf("a supported type must pass: %v", ferr)
	}
}

func TestScheduleLibraryItemChecksItsDefaultChannel(t *testing.T) {
	svc, store, _, ctx, _, video, _ := platformFixture(t, domain.OrgRoleOwner)
	item, err := store.CreateLibraryItem(ctx, &domain.LibraryItem{Title: "t", Content: "hi", MediaType: domain.MediaTypeNone, ChannelID: video})
	if err != nil {
		t.Fatal(err)
	}
	_, ferr := svc.ScheduleLibraryItem(ctx, item.ID, Targets{}, LibrarySchedule{ScheduledAt: svc.now().Add(time.Hour)})
	wantFail(t, ferr, http.StatusBadRequest, "TestPlat does not support media_type NONE (channel clips)")
}

func TestPlanBulkChecksEveryItemOnEveryTarget(t *testing.T) {
	svc, _, _, ctx, fb, video, _ := platformFixture(t, domain.OrgRoleOwner)
	at := svc.now().Add(time.Hour)
	image := BulkItem{Content: "ok", MediaType: "IMAGE", MediaURLs: []string{"https://x/a.png"}, ScheduledAt: &at}
	_, ferr := svc.PlanBulk(ctx, &BulkRequest{Targets: Targets{ChannelIDs: []string{fb, video}}, Items: []BulkItem{image}})
	wantFail(t, ferr, http.StatusBadRequest, "items[0]: TestPlat does not support media_type IMAGE (channel clips)")
	_, ferr = svc.PlanBulk(ctx, &BulkRequest{Targets: Targets{ChannelID: fb}, Items: []BulkItem{image, {Content: "x", LinkURL: "https://x", ScheduledAt: &at}}})
	wantFail(t, ferr, http.StatusBadRequest, "items[1]: Facebook does not support media_type LINK (channel svc-a)")
	clip := BulkItem{Content: "ok", MediaType: "VIDEO", MediaURLs: []string{"https://x/a.mp4"}, ScheduledAt: &at}
	commented := clip
	commented.Comments = []domain.CommentDraft{{Content: "first"}}
	_, ferr = svc.PlanBulk(ctx, &BulkRequest{Targets: Targets{ChannelID: video}, Items: []BulkItem{clip, commented}})
	wantFail(t, ferr, http.StatusBadRequest, "items[1]: TestPlat does not support comments (channel clips)")
}

type channelLookupFails struct{ database.Store }

func (channelLookupFails) GetChannelByID(context.Context, string) (*domain.Channel, error) {
	return nil, errors.New("db down")
}

func TestUpdateChecksThePlatformAfterPermissionAndState(t *testing.T) {
	svc, store, _, ctx, fb, _, unknown := platformFixture(t, domain.OrgRoleMember)
	add := func(channelID, status string) string {
		p, err := store.CreatePost(ctx, &domain.Post{ChannelID: channelID, Content: "hi", MediaType: domain.MediaTypeNone, Status: status, ScheduledAt: svc.now().Add(time.Hour)})
		if err != nil {
			t.Fatal(err)
		}
		return p.ID
	}
	video, urls, text, later := "VIDEO", []string{"https://x/a.mp4"}, "new", svc.now().Add(2*time.Hour)
	toVideo := domain.PostPatch{MediaType: &video, MediaURLs: &urls}
	scheduled, published, orphan := add(fb, domain.PostStatusScheduled), add(fb, domain.PostStatusPublished), add(unknown, domain.PostStatusScheduled)

	_, ferr := svc.Update(ctx, scheduled, toVideo)
	wantFail(t, ferr, http.StatusBadRequest, "Facebook does not support media_type VIDEO (channel svc-a)")
	_, ferr = svc.Update(ctx, orphan, domain.PostPatch{Content: &text})
	wantFail(t, ferr, http.StatusBadRequest, "platform TIKTOK is not supported (channel tok)")
	if got, _ := store.GetPostByID(ctx, scheduled); got.MediaType != domain.MediaTypeNone {
		t.Fatalf("a rejected edit must not be stored: %+v", got)
	}
	if _, ferr := svc.Update(ctx, orphan, domain.PostPatch{ScheduledAt: &later}); ferr != nil {
		t.Fatalf("a schedule-only edit must stay allowed: %v", ferr)
	}
	if _, ferr := svc.Update(ctx, published, toVideo); ferr == nil || ferr.Status != http.StatusConflict {
		t.Fatalf("a non-editable post must stay 409, got %v", ferr)
	}

	svc.WithStore(channelLookupFails{store})
	_, ferr = svc.Update(ctx, scheduled, domain.PostPatch{Content: &text})
	wantFail(t, ferr, http.StatusServiceUnavailable, "cannot verify the post's channel right now")
	svc.WithStore(store)

	for name, roles := range map[string]map[string]domain.GroupRole{"viewer": {fb: domain.GroupRoleViewer}, "no role": {}} {
		svc.perms = fakePerms{roles: roles}
		if _, ferr := svc.Update(ctx, scheduled, toVideo); ferr == nil || ferr.Status != http.StatusForbidden {
			t.Fatalf("%s must stay 403, got %v", name, ferr)
		}
	}
}

// The real Facebook descriptor (newFixture) accepts every media type the product has today, with comments.
func TestFacebookAcceptsEveryMediaType(t *testing.T) {
	for _, mediaType := range []string{domain.MediaTypeNone, domain.MediaTypeLink, domain.MediaTypeImage, domain.MediaTypeAlbum, domain.MediaTypeVideo, domain.MediaTypeReel} {
		t.Run(mediaType, func(t *testing.T) {
			svc, _, _, ctx, ids := newFixture(t, domain.OrgRoleOwner)
			link, urls, at := "https://x", []string{"https://x/a"}, svc.now().Add(time.Hour)
			comments := []domain.CommentDraft{{Content: "c"}}
			res, ferr := svc.Create(ctx, Targets{ChannelIDs: ids}, Draft{Content: "hi", LinkURL: link, MediaType: mediaType, MediaURLs: urls, Comments: comments, ScheduledAt: at}, Options{})
			if ferr != nil {
				t.Fatal(ferr)
			}
			if _, ferr := svc.PlanBulk(ctx, &BulkRequest{Targets: Targets{ChannelIDs: ids}, Items: []BulkItem{{Content: "hi", LinkURL: link, MediaType: mediaType, MediaURLs: urls, Comments: comments, ScheduledAt: &at}}}); ferr != nil {
				t.Fatal(ferr)
			}
			if _, ferr := svc.Update(ctx, res.Posts[0].ID, domain.PostPatch{MediaType: &mediaType, MediaURLs: &urls, LinkURL: &link}); ferr != nil {
				t.Fatal(ferr)
			}
		})
	}
}
