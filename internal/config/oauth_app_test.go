package config

import (
	"testing"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

func TestOAuthApp(t *testing.T) {
	c := &Config{
		FBAppID: "fb", FBAppSecret: "fb-secret", FBRedirectURI: "https://pp.example/cb",
		YouTubeClientID: "yt", YouTubeClientSecret: "yt-secret", YouTubeRedirectURI: "https://pp.example/yt",
		TikTokClientKey: "tt", TikTokClientSecret: "tt-secret", TikTokRedirectURI: "https://pp.example/tt",
	}
	for platform, want := range map[domain.PlatformType]OAuthAppConfig{
		domain.PlatformFacebook: {domain.OAuthApp{ClientID: "fb", ClientSecret: "fb-secret", RedirectURI: "https://pp.example/cb"}, "FB_APP_ID", "FB_APP_SECRET", "FB_REDIRECT_URI"},
		domain.PlatformYouTube:  {domain.OAuthApp{ClientID: "yt", ClientSecret: "yt-secret", RedirectURI: "https://pp.example/yt"}, "YOUTUBE_CLIENT_ID", "YOUTUBE_CLIENT_SECRET", "YOUTUBE_REDIRECT_URI"},
		domain.PlatformTikTok:   {domain.OAuthApp{ClientID: "tt", ClientSecret: "tt-secret", RedirectURI: "https://pp.example/tt"}, "TIKTOK_CLIENT_KEY", "TIKTOK_CLIENT_SECRET", "TIKTOK_REDIRECT_URI"},
	} {
		if app, ok := c.OAuthApp(platform); !ok || app != want {
			t.Errorf("%s: %+v %v", platform, app, ok)
		}
	}
	c.FBAppID = "your_facebook_app_id"
	if app, ok := c.OAuthApp(domain.PlatformFacebook); !ok || app.ClientID != "" || app.ClientSecret != "" {
		t.Errorf("the placeholder is not a configured app: %+v %v", app, ok)
	}
	if _, ok := c.OAuthApp("UNKNOWN"); ok {
		t.Error("a platform without settings has no application")
	}
}
