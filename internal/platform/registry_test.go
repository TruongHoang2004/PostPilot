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
	for _, name := range []string{"YOUTUBE_CLIENT_ID", "YOUTUBE_CLIENT_SECRET", "TIKTOK_CLIENT_KEY", "TIKTOK_CLIENT_SECRET"} {
		t.Setenv(name, "") // the shell may have it
	}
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

// An optional platform whose settings are wrong is left out, and does not keep the others from publishing.
func TestPlatformsNeedTheirSettings(t *testing.T) {
	complete := config.Config{FBGraphBaseURL: "https://graph.example",
		YouTubeClientID: "an-id", YouTubeClientSecret: "a-secret", YouTubeUploadsPerWorkspace: 20, YouTubeMaxVideoMB: 2048,
		TikTokClientKey: "a-key", TikTokClientSecret: "another-secret"}
	for name, tc := range map[string]struct {
		change func(*config.Config)
		want   string
		log    string // what the operator reads; empty: nothing is wrong
	}{
		"complete":                 {want: "[FACEBOOK TIKTOK YOUTUBE]"},
		"YouTube, not wanted":      {change: func(c *config.Config) { c.YouTubeClientID, c.YouTubeClientSecret = "", "" }, want: "[FACEBOOK TIKTOK]"},
		"YouTube, no id":           {change: func(c *config.Config) { c.YouTubeClientID = "" }, want: "[FACEBOOK TIKTOK]", log: "YouTube is left out\" missing=YOUTUBE_CLIENT_ID"},
		"YouTube, no secret":       {change: func(c *config.Config) { c.YouTubeClientSecret = "" }, want: "[FACEBOOK TIKTOK]", log: "YouTube is left out\" missing=YOUTUBE_CLIENT_SECRET"},
		"YouTube, no uploads":      {change: func(c *config.Config) { c.YouTubeUploadsPerWorkspace = 0 }, want: "[FACEBOOK TIKTOK]", log: "limits"},
		"YouTube, no size":         {change: func(c *config.Config) { c.YouTubeMaxVideoMB = -1 }, want: "[FACEBOOK TIKTOK]", log: "limits"},
		"YouTube, insecure server": {change: func(c *config.Config) { c.YouTubeAPIBaseURL = "http://youtube.example" }, want: "[FACEBOOK TIKTOK]", log: "https"},
		"TikTok, not wanted":       {change: func(c *config.Config) { c.TikTokClientKey, c.TikTokClientSecret = "", "" }, want: "[FACEBOOK YOUTUBE]"},
		"TikTok, no key":           {change: func(c *config.Config) { c.TikTokClientKey = "" }, want: "[FACEBOOK YOUTUBE]", log: "TikTok is left out\" missing=TIKTOK_CLIENT_KEY"},
		"TikTok, no secret":        {change: func(c *config.Config) { c.TikTokClientSecret = "" }, want: "[FACEBOOK YOUTUBE]", log: "TikTok is left out\" missing=TIKTOK_CLIENT_SECRET"},
		"TikTok, insecure server":  {change: func(c *config.Config) { c.TikTokAPIBaseURL = "http://tiktok.example" }, want: "[FACEBOOK YOUTUBE]", log: "https"},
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
			got := log.String()
			if !strings.Contains(got, tc.log) || (got == "") != (tc.log == "") {
				t.Errorf("log %q, want %q", got, tc.log)
			}
			for _, setting := range []string{"an-id", "a-secret", "a-key", "another-secret"} {
				if strings.Contains(got, setting) {
					t.Errorf("the log shows a setting: %q", got)
				}
			}
			if app, ok := OAuthApps(&cfg)(domain.PlatformYouTube); !ok || app.ClientID != cfg.YouTubeClientID || app.ClientSecret != cfg.YouTubeClientSecret {
				t.Errorf("application of YouTube %v %v", app.ClientID, ok)
			}
			if app, ok := OAuthApps(&cfg)(domain.PlatformTikTok); !ok || app.ClientID != cfg.TikTokClientKey || app.ClientSecret != cfg.TikTokClientSecret {
				t.Errorf("application of TikTok %v %v", app.ClientID, ok)
			}
		})
	}
}
