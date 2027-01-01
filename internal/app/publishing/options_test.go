package publishing

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/database"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

const (
	talkPlat = domain.PlatformType("TALKPLAT") // wants a title, and texts of up to 10 characters
	modePlat = domain.PlatformType("MODEPLAT") // knows itself what it needs
)

type talkRules struct{}

func (talkRules) NormalizeOptions(raw json.RawMessage) (json.RawMessage, error) {
	var o struct {
		Title string `json:"title,omitempty"`
		Loud  bool   `json:"loud,omitempty"`
	}
	if err := domain.DecodeOptions(raw, &o); err != nil {
		return nil, errors.New("TalkPlat options: " + err.Error())
	}
	o.Title = domain.CleanLine(o.Title)
	return json.Marshal(o)
}

func (talkRules) CheckPost(d domain.PostDraft) error {
	switch {
	case !strings.Contains(string(d.Options), `"title"`):
		return errors.New("TalkPlat needs a title")
	case len(d.Content) > 10:
		return errors.New("the text is too long for TalkPlat")
	case d.LinkURL != "":
		return errors.New("TalkPlat takes no link")
	}
	return nil
}

type modeRules struct{}

func (modeRules) NormalizeOptions(raw json.RawMessage) (json.RawMessage, error) {
	var o struct {
		Mode string `json:"mode"`
	}
	if err := domain.DecodeOptions(raw, &o); err != nil {
		return nil, errors.New("ModePlat options: " + err.Error())
	}
	if o.Mode != "" && o.Mode != "inbox" {
		return nil, errors.New("ModePlat options: mode must be inbox")
	}
	return json.RawMessage(`{"mode":"inbox"}`), nil
}

func (modeRules) CheckPost(d domain.PostDraft) error {
	if string(d.Options) != `{"mode":"inbox"}` {
		return errors.New("options were not normalised: " + string(d.Options))
	}
	return nil
}

// rulesCatalog knows two platforms with rules besides those of stubCatalog. off switches platforms off.
type rulesCatalog struct {
	stubCatalog
	off map[domain.PlatformType]bool
}

func (c rulesCatalog) Describe(p domain.PlatformType) (domain.PlatformDescriptor, bool) {
	switch {
	case c.off[p]:
		return domain.PlatformDescriptor{}, false
	case p == talkPlat:
		return domain.PlatformDescriptor{Platform: p, DisplayName: "TalkPlat", MediaTypes: []string{domain.MediaTypeNone, domain.MediaTypeVideo}}, true
	case p == modePlat:
		return domain.PlatformDescriptor{Platform: p, DisplayName: "ModePlat", MediaTypes: []string{domain.MediaTypeNone}, Comments: true}, true
	}
	return c.stubCatalog.Describe(p)
}

func (c rulesCatalog) Rules(p domain.PlatformType) domain.PostRules {
	switch {
	case c.off[p]:
	case p == talkPlat:
		return talkRules{}
	case p == modePlat:
		return modeRules{}
	}
	return nil
}

type optionsFixture struct {
	*Service
	t               *testing.T
	store           *database.InMemoryStore
	queue           *fakeQueue
	ctx             context.Context
	catalog         rulesCatalog
	page, talk, mod string // channels of Facebook, TalkPlat and ModePlat
}

func newOptionsFixture(t *testing.T, role domain.OrgRole) *optionsFixture {
	t.Helper()
	svc, store, queue, ctx, page, _, _ := platformFixture(t, role)
	f := &optionsFixture{Service: svc, t: t, store: store, queue: queue, ctx: ctx, catalog: rulesCatalog{off: map[domain.PlatformType]bool{}}, page: page}
	svc.platforms = f.catalog
	add := func(platform domain.PlatformType) string {
		ch, err := store.UpsertChannel(ctx, &domain.Channel{Platform: platform, ExternalID: string(platform), Name: strings.ToLower(string(platform)), EncryptedAccessToken: "t", TokenStatus: domain.TokenStatusActive, IsActive: true})
		if err != nil {
			t.Fatal(err)
		}
		svc.perms.(fakePerms).roles[ch.ID] = domain.GroupRoleEditor
		return ch.ID
	}
	f.talk, f.mod = add(talkPlat), add(modePlat)
	return f
}

func opts(raw ...string) domain.PlatformOptions {
	out := domain.PlatformOptions{}
	for i := 0; i < len(raw); i += 2 {
		out[domain.PlatformType(raw[i])] = json.RawMessage(raw[i+1])
	}
	return out
}

func optionsText(o domain.PlatformOptions) string {
	if o == nil {
		return "-"
	}
	raw, _ := json.Marshal(o)
	return string(raw)
}

func (f *optionsFixture) post(channel string, draft Draft) *domain.Post {
	f.t.Helper()
	draft.ScheduledAt = time.Now().Add(240 * time.Hour) // the store has the real clock
	if draft.Content == "" {
		draft.Content = "hi"
	}
	res, ferr := f.Create(f.ctx, Targets{ChannelID: channel}, draft, Options{})
	if ferr != nil {
		f.t.Fatal(ferr)
	}
	return res.Posts[0]
}

func (f *optionsFixture) stored(id string) *domain.Post {
	f.t.Helper()
	p, err := f.store.GetPostByID(f.ctx, id)
	if err != nil {
		f.t.Fatal(err)
	}
	return p
}

// Every way to write new posts: the options of each target's platform are normalised, checked and stored, and nothing is
// written when one target refuses.
func TestOptionsOfNewPosts(t *testing.T) {
	type result struct {
		posts []*domain.Post
		ferr  *Error
	}
	ways := map[string]func(f *optionsFixture, d Draft, channels ...string) result{
		"create": func(f *optionsFixture, d Draft, channels ...string) result {
			d.ScheduledAt = f.now().Add(time.Hour)
			res, ferr := f.Create(f.ctx, Targets{ChannelIDs: channels}, d, Options{})
			if ferr != nil {
				return result{ferr: ferr}
			}
			return result{posts: res.Posts}
		},
		"bulk": func(f *optionsFixture, d Draft, channels ...string) result {
			at := f.now().Add(time.Hour)
			good := BulkItem{Content: "ok", ScheduledAt: &at, PlatformOptions: opts("TALKPLAT", `{"title":"first"}`)}
			req := func() *BulkRequest {
				return &BulkRequest{Targets: Targets{ChannelIDs: channels}, Items: []BulkItem{good, {Content: d.Content, LinkURL: d.LinkURL, ScheduledAt: &at, PlatformOptions: d.PlatformOptions}}}
			}
			_, preview := f.PlanBulk(f.ctx, req())
			res, ferr := f.CreateBulk(f.ctx, req())
			if (preview == nil) != (ferr == nil) || (preview != nil && *preview != *ferr) {
				t.Errorf("preview says %v, create says %v", preview, ferr)
			}
			if ferr != nil {
				if rest, ok := strings.CutPrefix(ferr.Message, "items[1]: "); ok {
					ferr.Message = rest
				} else {
					t.Errorf("%q does not name the item", ferr.Message)
				}
				return result{ferr: ferr}
			}
			return result{posts: res.Posts[len(channels):]}
		},
	}
	for way, write := range ways {
		t.Run(way, func(t *testing.T) {
			for name, c := range map[string]struct {
				draft   Draft
				targets string // one letter each: page, talk, mode
				want    string // options per post, or the refusal
			}{
				"own platform only": {Draft{PlatformOptions: opts("TALKPLAT", `{"loud":true,"title":" a\n b "}`, "MODEPLAT", `{}`)}, "ptm",
					`- | {"TALKPLAT":{"title":"a b","loud":true}} | {"MODEPLAT":{"mode":"inbox"}}`},
				"none sent, the platform fills them in": {Draft{}, "pm", `- | {"MODEPLAT":{"mode":"inbox"}}`},
				"null is none":                          {Draft{PlatformOptions: opts("MODEPLAT", `null`)}, "m", `{"MODEPLAT":{"mode":"inbox"}}`},
				"none sent, the platform needs some":    {Draft{}, "pt", "TalkPlat needs a title (channel talkplat)"},
				"platform without a target":             {Draft{PlatformOptions: opts("TALKPLAT", `{"title":"a"}`)}, "p", `-`},
				"unfinished, but without a target":      {Draft{PlatformOptions: opts("TALKPLAT", `{}`)}, "m", `{"MODEPLAT":{"mode":"inbox"}}`},
				"unknown platform":                      {Draft{PlatformOptions: opts("NOPLAT", `{}`)}, "p", `platform_options: platform "NOPLAT" is not supported`},
				"platform in lower case":                {Draft{PlatformOptions: opts("talkplat", `{}`)}, "p", `platform_options: platform "talkplat" is not supported`},
				"no platform":                           {Draft{PlatformOptions: opts("", `{}`)}, "p", `platform_options: platform "" is not supported`},
				"platform without options":              {Draft{PlatformOptions: opts("FACEBOOK", `{}`)}, "p", `platform_options: Facebook takes no options`},
				"unknown field":                         {Draft{PlatformOptions: opts("TALKPLAT", `{"title":"a","tilte":"b"}`)}, "pt", `TalkPlat options: unknown field "tilte" (channel talkplat)`},
				"wrong type":                            {Draft{PlatformOptions: opts("TALKPLAT", `{"title":7}`)}, "t", `TalkPlat options: title has the wrong type (channel talkplat)`},
				"not an object":                         {Draft{PlatformOptions: opts("TALKPLAT", `["a"]`)}, "t", `TalkPlat options: must be a JSON object (channel talkplat)`},
				"too large":                             {Draft{PlatformOptions: opts("TALKPLAT", `{"title":"`+strings.Repeat("a", 16<<10)+`"}`)}, "t", `TalkPlat options: larger than 16 KiB (channel talkplat)`},
				"NUL":                                   {Draft{PlatformOptions: opts("TALKPLAT", `{"title":"a\u0000b"}`)}, "t", `{"TALKPLAT":{"title":"a b"}}`},
				"text":                                  {Draft{Content: "eleven char", PlatformOptions: opts("TALKPLAT", `{"title":"a"}`)}, "pt", `the text is too long for TalkPlat (channel talkplat)`},
			} {
				t.Run(name, func(t *testing.T) {
					f := newOptionsFixture(t, domain.OrgRoleOwner)
					if c.draft.Content == "" {
						c.draft.Content = "hi"
					}
					var channels []string
					for _, l := range c.targets {
						channels = append(channels, map[rune]string{'p': f.page, 't': f.talk, 'm': f.mod}[l])
					}
					got := write(f, c.draft, channels...)
					if got.ferr != nil {
						if got.ferr.Status != http.StatusBadRequest || got.ferr.Message != c.want {
							t.Fatalf("got %d %q\nwant 400 %q", got.ferr.Status, got.ferr.Message, c.want)
						}
						if posts, _ := f.store.QueryPosts(f.ctx, domain.PostQuery{}); len(posts) != 0 {
							t.Fatalf("%d posts were written", len(posts))
						}
						return
					}
					var parts []string
					for _, p := range got.posts {
						if stored := optionsText(f.stored(p.ID).PlatformOptions); stored != optionsText(p.PlatformOptions) {
							t.Errorf("answered %s, stored %s", optionsText(p.PlatformOptions), stored)
						}
						parts = append(parts, optionsText(p.PlatformOptions))
					}
					if text := strings.Join(parts, " | "); text != c.want {
						t.Fatalf("got  %s\nwant %s", text, c.want)
					}
				})
			}
		})
	}
}

func TestOptionsInEdits(t *testing.T) {
	const old = `{"TALKPLAT":{"title":"old"}}`
	text := func(s string) *string { return &s }
	set := func(raw ...string) *domain.PlatformOptions { o := opts(raw...); return &o }
	later := time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC)
	comment := []domain.CommentDraft{{Content: "first"}}
	for name, c := range map[string]struct {
		patch domain.PostPatch
		want  string // the options afterwards, or the refusal
	}{
		"not named":                    {domain.PostPatch{Content: text("new")}, old},
		"new ones":                     {domain.PostPatch{PlatformOptions: set("TALKPLAT", `{"title":" new ","loud":true}`)}, `{"TALKPLAT":{"title":"new","loud":true}}`},
		"the same":                     {domain.PostPatch{PlatformOptions: set("TALKPLAT", ` { "title" : "old" } `)}, old},
		"removed, but the title":       {domain.PostPatch{PlatformOptions: set()}, "TalkPlat needs a title (channel talkplat)"},
		"another platform":             {domain.PostPatch{PlatformOptions: set("TALKPLAT", `{"title":"old"}`, "MODEPLAT", `{}`)}, "platform_options may only name TALKPLAT, the platform of this post"},
		"unknown field":                {domain.PostPatch{PlatformOptions: set("TALKPLAT", `{"title":"new","x":1}`)}, `TalkPlat options: unknown field "x" (channel talkplat)`},
		"text against the stored ones": {domain.PostPatch{Content: text("eleven char")}, "the text is too long for TalkPlat (channel talkplat)"},
		"a link":                       {domain.PostPatch{LinkURL: text("https://a.example")}, "TalkPlat takes no link (channel talkplat)"},
		"comments":                     {domain.PostPatch{Comments: &comment}, "TalkPlat does not support comments (channel talkplat)"},
		"time only":                    {domain.PostPatch{ScheduledAt: &later}, old},
	} {
		t.Run(name, func(t *testing.T) {
			f := newOptionsFixture(t, domain.OrgRoleOwner)
			post := f.post(f.talk, Draft{PlatformOptions: opts("TALKPLAT", `{"title":"old"}`)})
			got, ferr := f.Update(f.ctx, post.ID, c.patch)
			if ferr != nil {
				if ferr.Status != http.StatusBadRequest || ferr.Message != c.want {
					t.Fatalf("got %d %q\nwant 400 %q", ferr.Status, ferr.Message, c.want)
				}
				if stored := f.stored(post.ID); optionsText(stored.PlatformOptions) != old || stored.Content != "hi" {
					t.Fatalf("a refused edit changed the post: %+v", stored)
				}
				return
			}
			if optionsText(got.PlatformOptions) != c.want || optionsText(f.stored(post.ID).PlatformOptions) != c.want {
				t.Fatalf("got %s, stored %s\nwant %s", optionsText(got.PlatformOptions), optionsText(f.stored(post.ID).PlatformOptions), c.want)
			}
			if f.stored(post.ID).UpdatedAt.Equal(post.UpdatedAt) != (name == "the same") {
				t.Fatal("written although nothing has changed, or the other way round")
			}
		})
	}
	t.Run("the platform fills them in again", func(t *testing.T) {
		for _, none := range []*domain.PlatformOptions{set(), set("MODEPLAT", `null`), set("MODEPLAT", `{}`)} {
			f := newOptionsFixture(t, domain.OrgRoleOwner)
			post := f.post(f.mod, Draft{})
			got, ferr := f.Update(f.ctx, post.ID, domain.PostPatch{PlatformOptions: none})
			if ferr != nil || optionsText(got.PlatformOptions) != `{"MODEPLAT":{"mode":"inbox"}}` || !f.stored(post.ID).UpdatedAt.Equal(post.UpdatedAt) {
				t.Fatalf("got %+v, %v", got, ferr)
			}
		}
	})
	t.Run("a post of Facebook", func(t *testing.T) {
		f := newOptionsFixture(t, domain.OrgRoleOwner)
		post := f.post(f.page, Draft{})
		if got, ferr := f.Update(f.ctx, post.ID, domain.PostPatch{PlatformOptions: set()}); ferr != nil || got.PlatformOptions != nil {
			t.Fatalf("none instead of none: %+v, %v", got, ferr)
		}
		for _, some := range []string{`{}`, `null`} {
			_, ferr := f.Update(f.ctx, post.ID, domain.PostPatch{PlatformOptions: set("FACEBOOK", some)})
			wantFail(t, ferr, http.StatusBadRequest, "platform_options: Facebook takes no options")
		}
	})
	t.Run("the platform is switched off", func(t *testing.T) {
		f := newOptionsFixture(t, domain.OrgRoleOwner)
		post := f.post(f.talk, Draft{PlatformOptions: opts("TALKPLAT", `{"title":"old"}`)})
		f.catalog.off[talkPlat] = true
		if got, ferr := f.Update(f.ctx, post.ID, domain.PostPatch{ScheduledAt: &later, PlatformOptions: set("TALKPLAT", `{"title":"old"}`)}); ferr != nil || !got.ScheduledAt.Equal(later) {
			t.Fatalf("a new time with the options the post has: %+v, %v", got, ferr)
		}
		_, ferr := f.Update(f.ctx, post.ID, domain.PostPatch{PlatformOptions: set("TALKPLAT", `{"title":"new"}`)})
		wantFail(t, ferr, http.StatusBadRequest, `platform_options: platform "TALKPLAT" is not supported`)
	})
}

// Options are content: what an approver has read cannot be changed by an EDITOR without another review.
func TestChangedOptionsAreReviewedAgain(t *testing.T) {
	f := newOptionsFixture(t, domain.OrgRoleMember)
	group, err := f.store.CreateChannelGroup(f.ctx, &domain.ChannelGroup{Name: "strict", RequireApproval: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.SetChannelGroupChannels(f.ctx, domain.DefaultOrganizationID, group.ID, []string{f.talk, f.mod}); err != nil {
		t.Fatal(err)
	}
	approved := func(channel string, options domain.PlatformOptions) string {
		post := f.post(channel, Draft{PlatformOptions: options})
		if _, err := f.store.ReviewPost(f.ctx, post.ID, domain.DefaultUserID, domain.ApprovalActionApproved, ""); err != nil {
			t.Fatal(err)
		}
		return post.ID
	}
	talk, mod := approved(f.talk, opts("TALKPLAT", `{"title":"old"}`)), approved(f.mod, nil)
	later := time.Now().Add(480 * time.Hour)
	for _, c := range []struct {
		post, options, status, changed string
	}{
		{mod, `{}`, domain.PostStatusScheduled, "[scheduled_at]"}, // the platform knows itself what it needs
		{mod, `{"MODEPLAT":{}}`, domain.PostStatusScheduled, "[scheduled_at]"},
		{talk, `{"TALKPLAT":{"title":"old"}}`, domain.PostStatusScheduled, "[scheduled_at]"},
		{talk, `{"TALKPLAT":{"title":" old ","loud":false}}`, domain.PostStatusScheduled, "[scheduled_at]"},
		{talk, `{"TALKPLAT":{"title":"new"}}`, domain.PostStatusPendingApproval, "[platform_options scheduled_at]"},
	} {
		var o domain.PlatformOptions
		if err := json.Unmarshal([]byte(c.options), &o); err != nil {
			t.Fatal(err)
		}
		got, ferr := f.Update(f.ctx, c.post, domain.PostPatch{ScheduledAt: &later, PlatformOptions: &o})
		if ferr != nil || got.Status != c.status {
			t.Fatalf("%s: got %+v, %v, want status %s", c.options, got, ferr, c.status)
		}
		logs, err := f.store.ListAuditLogs(f.ctx, domain.DefaultOrganizationID, 1)
		if err != nil || len(logs) != 1 {
			t.Fatal(logs, err)
		}
		var details struct{ Changed []string }
		if json.Unmarshal(logs[0].Details, &details); logs[0].Action != "POST_UPDATE" || "["+strings.Join(details.Changed, " ")+"]" != c.changed {
			t.Fatalf("%s: audit entry %s %s, want changed %s", c.options, logs[0].Action, logs[0].Details, c.changed)
		}
	}
}

// Sent again with an empty text: Facebook has always kept the text, a platform with rules judges the empty one.
func TestEmptyTextOnResubmission(t *testing.T) {
	empty := ""
	for _, c := range []struct {
		channel func(f *optionsFixture) string
		options domain.PlatformOptions
		want    string
	}{
		{func(f *optionsFixture) string { return f.page }, nil, "hi"},
		{func(f *optionsFixture) string { return f.talk }, opts("TALKPLAT", `{"title":"a"}`), ""},
	} {
		f := newOptionsFixture(t, domain.OrgRoleOwner)
		asset, video := "https://cdn.example/a.mp4", domain.MediaTypeVideo
		draft := Draft{Content: "hi", PlatformOptions: c.options}
		if c.options != nil { // a post needs a text or a file
			draft.MediaType, draft.MediaURLs = video, []string{asset}
		}
		res, ferr := f.Create(f.ctx, Targets{ChannelID: c.channel(f)}, draft, Options{SubmitForApproval: true})
		if ferr != nil {
			t.Fatal(ferr)
		}
		if _, err := f.store.ReviewPost(f.ctx, res.Posts[0].ID, domain.DefaultUserID, domain.ApprovalActionRejected, "no"); err != nil {
			t.Fatal(err)
		}
		got, ferr := f.Resubmit(f.ctx, res.Posts[0].ID, domain.PostPatch{Content: &empty})
		if ferr != nil || got.Content != c.want || got.Status != domain.PostStatusPendingApproval {
			t.Fatalf("got %+v, %v, want the text %q", got, ferr, c.want)
		}
	}
}

// Sent for review again, a post is held to the same rules as in any other edit.
func TestOptionsOnResubmission(t *testing.T) {
	for options, want := range map[string]string{
		`{"TALKPLAT":{"title":" new "}}`:               "",
		`{"TALKPLAT":{"title":"new"},"MODEPLAT":{}}`:   "platform_options may only name TALKPLAT, the platform of this post",
		`{"MODEPLAT":{}}`:                              "platform_options may only name TALKPLAT, the platform of this post",
		`{"TALKPLAT":{"title":"new","secret":"text"}}`: `TalkPlat options: unknown field "secret" (channel talkplat)`,
	} {
		f := newOptionsFixture(t, domain.OrgRoleOwner)
		res, ferr := f.Create(f.ctx, Targets{ChannelID: f.talk}, Draft{Content: "hi", PlatformOptions: opts("TALKPLAT", `{"title":"old"}`)}, Options{SubmitForApproval: true})
		if ferr != nil {
			t.Fatal(ferr)
		}
		id := res.Posts[0].ID
		if _, err := f.store.ReviewPost(f.ctx, id, domain.DefaultUserID, domain.ApprovalActionRejected, "no"); err != nil {
			t.Fatal(err)
		}
		var sent domain.PlatformOptions
		if err := json.Unmarshal([]byte(options), &sent); err != nil {
			t.Fatal(err)
		}
		_, ferr = f.Resubmit(f.ctx, id, domain.PostPatch{PlatformOptions: &sent})
		status, kept := domain.PostStatusPendingApproval, `{"TALKPLAT":{"title":"new"}}`
		if want != "" {
			wantFail(t, ferr, http.StatusBadRequest, want)
			status, kept = domain.PostStatusRejected, `{"TALKPLAT":{"title":"old"}}`
		} else if ferr != nil {
			t.Fatal(ferr)
		}
		if got := f.stored(id); got.Status != status || optionsText(got.PlatformOptions) != kept {
			t.Errorf("%s: stored %s with %s", options, got.Status, optionsText(got.PlatformOptions))
		}
	}
}

func TestOptionsInTheLibrary(t *testing.T) {
	f := newOptionsFixture(t, domain.OrgRoleOwner)
	create := func(o domain.PlatformOptions) (*domain.LibraryItem, *Error) {
		return f.CreateLibraryItem(f.ctx, LibraryInput{Title: "t", Content: "hi", PlatformOptions: o})
	}
	schedule := func(id string, channels ...string) (string, *Error) {
		res, ferr := f.ScheduleLibraryItem(f.ctx, id, Targets{ChannelIDs: channels}, LibrarySchedule{ScheduledAt: f.now().Add(time.Hour)})
		if ferr != nil {
			return "", ferr
		}
		var parts []string
		for _, p := range res.Posts {
			parts = append(parts, optionsText(p.PlatformOptions))
		}
		return strings.Join(parts, " | "), nil
	}
	item, ferr := create(opts("TALKPLAT", `{"loud":true}`, "MODEPLAT", `{}`)) // unfinished: no title
	if ferr != nil || optionsText(item.PlatformOptions) != `{"MODEPLAT":{"mode":"inbox"},"TALKPLAT":{"loud":true}}` {
		t.Fatalf("got %+v, %v", item, ferr)
	}
	for _, bad := range []struct{ platform, options, want string }{
		{"TALKPLAT", `{"x":1}`, `TalkPlat options: unknown field "x"`},
		{"NOPLAT", `{}`, `platform_options: platform "NOPLAT" is not supported`},
		{"FACEBOOK", `{}`, `platform_options: Facebook takes no options`},
	} {
		_, ferr := create(opts(bad.platform, bad.options))
		wantFail(t, ferr, http.StatusBadRequest, bad.want)
		o := opts(bad.platform, bad.options)
		_, ferr = f.UpdateLibraryItem(f.ctx, item.ID, domain.LibraryPatch{PlatformOptions: &o})
		wantFail(t, ferr, http.StatusBadRequest, bad.want)
	}

	loud := opts("TALKPLAT", ` { "loud" : true, "title" : " " } `, "MODEPLAT", `{}`)
	if got, ferr := f.UpdateLibraryItem(f.ctx, item.ID, domain.LibraryPatch{PlatformOptions: &loud}); ferr != nil || optionsText(got.PlatformOptions) != optionsText(item.PlatformOptions) {
		t.Fatalf("an edited item is stored as its platforms write it: %+v, %v", got, ferr)
	}
	if logs, err := f.store.ListAuditLogs(f.ctx, domain.DefaultOrganizationID, 1); err != nil || logs[0].Action != "LIBRARY_UPDATE" || !strings.Contains(string(logs[0].Details), `"content_changed":true`) {
		t.Fatalf("options are content: %+v, %v", logs, err)
	}

	_, ferr = schedule(item.ID, f.page, f.talk)
	wantFail(t, ferr, http.StatusBadRequest, "TalkPlat needs a title (channel talkplat)")
	if posts, _ := f.store.QueryPosts(f.ctx, domain.PostQuery{}); len(posts) != 0 {
		t.Fatalf("%d posts were written", len(posts))
	}
	if got, ferr := schedule(item.ID, f.page, f.mod); ferr != nil || got != `- | {"MODEPLAT":{"mode":"inbox"}}` {
		t.Fatalf("got %s, %v", got, ferr)
	}

	// A platform is switched off for the moment: its options stay, and the item can still be edited and go elsewhere.
	f.catalog.off[talkPlat] = true
	text, same := "new", opts("TALKPLAT", `{"loud":true}`, "MODEPLAT", `{"mode":"inbox"}`)
	got, ferr := f.UpdateLibraryItem(f.ctx, item.ID, domain.LibraryPatch{Content: &text, PlatformOptions: &same})
	if ferr != nil || optionsText(got.PlatformOptions) != `{"MODEPLAT":{"mode":"inbox"},"TALKPLAT":{"loud":true}}` || got.Content != text {
		t.Fatalf("got %+v, %v", got, ferr)
	}
	if got, ferr := schedule(item.ID, f.mod); ferr != nil || got != `{"MODEPLAT":{"mode":"inbox"}}` {
		t.Fatalf("got %s, %v", got, ferr)
	}
	_, ferr = schedule(item.ID, f.talk)
	wantFail(t, ferr, http.StatusBadRequest, "platform TALKPLAT is not supported (channel talkplat)")
	f.catalog.off[talkPlat] = false

	none := domain.PlatformOptions{}
	if got, ferr := f.UpdateLibraryItem(f.ctx, item.ID, domain.LibraryPatch{PlatformOptions: &none}); ferr != nil || got.PlatformOptions != nil {
		t.Fatalf("{} removes them: %+v, %v", got, ferr)
	}
}

// Taken off the calendar, a post becomes its source item again when that has the same options for the post's platform.
func TestUnscheduleComparesOptions(t *testing.T) {
	for name, c := range map[string]struct {
		channel func(f *optionsFixture) string
		item    domain.PlatformOptions
		change  domain.PlatformOptions // the item afterwards; nil: unchanged
		again   bool                   // the source item is used again
		draft   string                 // options of the new draft
	}{
		"same":                              {func(f *optionsFixture) string { return f.talk }, opts("TALKPLAT", `{"title":"a"}`), nil, true, ""},
		"options of another platform":       {func(f *optionsFixture) string { return f.talk }, opts("TALKPLAT", `{"title":"a"}`, "MODEPLAT", `{}`), nil, true, ""},
		"filled in by the platform":         {func(f *optionsFixture) string { return f.mod }, nil, nil, true, ""},
		"those of another platform changed": {func(f *optionsFixture) string { return f.mod }, opts("TALKPLAT", `{"title":"a"}`), opts("TALKPLAT", `{"title":"b"}`), true, ""},
		"changed":                           {func(f *optionsFixture) string { return f.talk }, opts("TALKPLAT", `{"title":"a"}`), opts("TALKPLAT", `{"title":"b"}`), false, `{"TALKPLAT":{"title":"a"}}`},
	} {
		t.Run(name, func(t *testing.T) {
			f := newOptionsFixture(t, domain.OrgRoleOwner)
			item, ferr := f.CreateLibraryItem(f.ctx, LibraryInput{Title: "t", Content: "hi", PlatformOptions: c.item})
			if ferr != nil {
				t.Fatal(ferr)
			}
			res, ferr := f.ScheduleLibraryItem(f.ctx, item.ID, Targets{ChannelID: c.channel(f)}, LibrarySchedule{ScheduledAt: f.now().Add(time.Hour)})
			if ferr != nil {
				t.Fatal(ferr)
			}
			if c.change != nil {
				if _, ferr := f.UpdateLibraryItem(f.ctx, item.ID, domain.LibraryPatch{PlatformOptions: &c.change}); ferr != nil {
					t.Fatal(ferr)
				}
			}
			got, ferr := f.Unschedule(f.ctx, res.Posts[0].ID)
			if ferr != nil {
				t.Fatal(ferr)
			}
			if (got.ID == item.ID) != c.again || (!c.again && optionsText(got.PlatformOptions) != c.draft) {
				t.Fatalf("got item %s (%s) with %s, want again=%v", got.ID, item.ID, optionsText(got.PlatformOptions), c.again)
			}
		})
	}
}
