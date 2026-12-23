package platform

import (
	"reflect"
	"testing"

	"github.com/TruongHoang2004/PostPilot/internal/config"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

func TestNewRegistryRefusesNoPlatform(t *testing.T) {
	if reg, err := NewRegistry(Deps{}); err == nil || reg != nil {
		t.Fatalf("want an error and no registry, got %v, %v", reg, err)
	}
}

func TestBuildFromConfigRegistersFacebook(t *testing.T) {
	reg, client, err := BuildFromConfig(config.Load())
	if err != nil || client == nil {
		t.Fatalf("build: client=%v err=%v", client, err)
	}
	want := []domain.PlatformDescriptor{{
		Platform: "FACEBOOK", DisplayName: "Facebook", AccountNoun: "Page",
		MediaTypes: []string{"NONE", "LINK", "IMAGE", "ALBUM", "VIDEO", "REEL"}, Comments: true,
	}}
	if got := reg.Platforms(); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v want %+v", got, want)
	}
	if got := Names(reg); got != "[FACEBOOK]" {
		t.Fatalf("got %s", got)
	}
	pub, err := reg.Get(domain.PlatformFacebook)
	if err != nil {
		t.Fatal(err)
	}
	if got := pub.(domain.Permalinker).PermalinkURL(domain.Channel{}, "1_2"); got != "https://facebook.com/1_2" {
		t.Fatalf("permalink %s", got)
	}
}
