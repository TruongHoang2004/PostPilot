package domain

import (
	"context"
	"reflect"
	"testing"
	"time"
)

// describedPublisher is an adapter with an arbitrary descriptor and no optional capability.
type describedPublisher struct {
	stubPublisher
	desc PlatformDescriptor
}

func (d describedPublisher) Describe() PlatformDescriptor { return d.desc }

type commentingPublisher struct{ describedPublisher }

func (commentingPublisher) Comment(context.Context, CommentRequest) (*CommentResult, error) {
	return &CommentResult{}, nil
}

// quotaPublisher has a quota that all workspaces share.
type quotaPublisher struct{ describedPublisher }

func (quotaPublisher) WorkspaceShare(time.Time) (int, string, time.Time) { return 1, "p", time.Time{} }

func validDescriptor() PlatformDescriptor {
	return PlatformDescriptor{Platform: PlatformTikTok, DisplayName: "TikTok", AccountNoun: "Account", MediaTypes: []string{MediaTypeVideo, MediaTypeReel}}
}

func described(edit func(*PlatformDescriptor)) describedPublisher {
	d := validDescriptor()
	if edit != nil {
		edit(&d)
	}
	return describedPublisher{stubPublisher{PlatformTikTok}, d}
}

func TestRegistryRefusesInconsistentAdapters(t *testing.T) {
	good := described(nil)
	for name, adapters := range map[string][]PublisherPort{
		"nil adapter":            {good, nil},
		"duplicate platform":     {good, good},
		"platform mismatch":      {described(func(d *PlatformDescriptor) { d.Platform = PlatformTwitter })},
		"empty display name":     {described(func(d *PlatformDescriptor) { d.DisplayName = "" })},
		"empty account noun":     {described(func(d *PlatformDescriptor) { d.AccountNoun = "" })},
		"no media types":         {described(func(d *PlatformDescriptor) { d.MediaTypes = nil })},
		"unknown media type":     {described(func(d *PlatformDescriptor) { d.MediaTypes = []string{"HOLOGRAM"} })},
		"duplicate media type":   {described(func(d *PlatformDescriptor) { d.MediaTypes = []string{MediaTypeVideo, MediaTypeVideo} })},
		"comments without port":  {described(func(d *PlatformDescriptor) { d.Comments = true })},
		"port without comments":  {commentingPublisher{good}},
		"quota without limits":   {quotaPublisher{good}},
		"valid then invalid one": {stubPublisher{PlatformFacebook}, described(func(d *PlatformDescriptor) { d.DisplayName = "" })},
	} {
		t.Run(name, func(t *testing.T) {
			if reg, err := NewPublisherRegistry(adapters...); err == nil || reg != nil {
				t.Fatalf("want an error and no registry, got %v, %v", reg, err)
			}
		})
	}
}

func TestRegistryTakesAQuotaWithLimits(t *testing.T) {
	if _, err := NewPublisherRegistry(quotaPublisher{described(func(d *PlatformDescriptor) { d.HasLimits = true })}); err != nil {
		t.Fatal(err)
	}
}

func TestRegistryDescribesSortedImmutablePlatforms(t *testing.T) {
	commenting := commentingPublisher{described(func(d *PlatformDescriptor) { d.Comments = true })}
	reg, err := NewPublisherRegistry(commenting, stubPublisher{PlatformFacebook})
	if err != nil {
		t.Fatal(err)
	}
	list := reg.Platforms()
	if len(list) != 2 || list[0].Platform != PlatformFacebook || list[1].Platform != PlatformTikTok {
		t.Fatalf("platforms must be sorted, got %+v", list)
	}
	if d, ok := reg.Describe(""); !ok || d.Platform != PlatformFacebook {
		t.Fatalf("empty platform must mean FACEBOOK, got %+v %v", d, ok)
	}
	if _, ok := reg.Describe(PlatformLinkedIn); ok {
		t.Fatal("LINKEDIN is not registered")
	}

	want := validDescriptor()
	want.Comments = true
	list[1].MediaTypes[0] = "CHANGED"
	d, _ := reg.Describe(PlatformTikTok)
	d.MediaTypes[0] = "CHANGED"
	commenting.desc.MediaTypes[0] = "CHANGED"
	if got, _ := reg.Describe(PlatformTikTok); !reflect.DeepEqual(got, want) {
		t.Fatalf("callers and adapters must not be able to change the registry, got %+v", got)
	}
	if !want.SupportsMediaType(MediaTypeReel) || want.SupportsMediaType(MediaTypeImage) {
		t.Fatal("SupportsMediaType must follow the declared list")
	}
}

func TestEmptyRegistryListsNoPlatforms(t *testing.T) {
	reg, err := NewPublisherRegistry()
	if err != nil || reg.Platforms() == nil || len(reg.Platforms()) != 0 {
		t.Fatalf("want an empty non-nil list, got %v %v", reg, err)
	}
}
