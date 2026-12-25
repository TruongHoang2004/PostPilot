package platform

import (
	"bytes"
	"log/slog"
	"reflect"
	"strings"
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
	t.Setenv("YOUTUBE_CLIENT_ID", "") // the shell may have it
	t.Setenv("YOUTUBE_CLIENT_SECRET", "")
	reg, client, err := BuildFromConfig(config.Load(), slog.New(slog.DiscardHandler))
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

func TestYouTubeNeedsItsSettings(t *testing.T) {
	complete := config.Config{FBGraphBaseURL: "https://graph.example", YouTubeClientID: "an-id", YouTubeClientSecret: "a-secret", YouTubeUploadsPerWorkspace: 20, YouTubeMaxVideoMB: 2048}
	for name, tc := range map[string]struct {
		change func(*config.Config)
		want   string
		log    string // what the operator reads; empty: nothing is wrong
	}{
		"complete":        {want: "[FACEBOOK YOUTUBE]"},
		"not wanted":      {change: func(c *config.Config) { c.YouTubeClientID, c.YouTubeClientSecret = "", "" }, want: "[FACEBOOK]"},
		"no id":           {change: func(c *config.Config) { c.YouTubeClientID = "" }, want: "[FACEBOOK]", log: "YOUTUBE_CLIENT_ID"},
		"no secret":       {change: func(c *config.Config) { c.YouTubeClientSecret = "" }, want: "[FACEBOOK]", log: "YOUTUBE_CLIENT_SECRET"},
		"no uploads":      {change: func(c *config.Config) { c.YouTubeUploadsPerWorkspace = 0 }, want: "[FACEBOOK]", log: "limits"},
		"no size":         {change: func(c *config.Config) { c.YouTubeMaxVideoMB = -1 }, want: "[FACEBOOK]", log: "limits"},
		"insecure server": {change: func(c *config.Config) { c.YouTubeAPIBaseURL = "http://youtube.example" }, want: "[FACEBOOK]", log: "https"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, log := complete, &bytes.Buffer{}
			if tc.change != nil {
				tc.change(&cfg)
			}
			reg, _, err := BuildFromConfig(&cfg, slog.New(slog.NewTextHandler(log, nil)))
			if err != nil {
				t.Fatal(err)
			}
			if got := Names(reg); got != tc.want {
				t.Errorf("registered %s, want %s", got, tc.want)
			}
			if got := log.String(); !strings.Contains(got, tc.log) || (got == "") != (tc.log == "") || strings.Contains(got, "a-secret") || strings.Contains(got, "an-id") {
				t.Errorf("log %q, want %q", got, tc.log)
			}
			if app, ok := OAuthApps(&cfg)(domain.PlatformYouTube); !ok || app.ClientID != cfg.YouTubeClientID || app.ClientSecret != cfg.YouTubeClientSecret {
				t.Errorf("application %v %v", app.ClientID, ok)
			}
		})
	}
}
