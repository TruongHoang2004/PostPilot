package config

import (
	"testing"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

func TestOAuthApp(t *testing.T) {
	c := &Config{FBAppID: "id", FBAppSecret: "secret", FBRedirectURI: "https://pp.example/cb"}
	app, ok := c.OAuthApp(domain.PlatformFacebook)
	if !ok || app.OAuthApp != (domain.OAuthApp{ClientID: "id", ClientSecret: "secret", RedirectURI: "https://pp.example/cb"}) ||
		app.ClientIDEnv != "FB_APP_ID" || app.RedirectEnv != "FB_REDIRECT_URI" {
		t.Fatalf("got %+v %v", app, ok)
	}
	c.FBAppID = "your_facebook_app_id"
	if app, ok = c.OAuthApp(domain.PlatformFacebook); !ok || app.ClientID != "" || app.ClientSecret != "" {
		t.Fatalf("the placeholder is not a configured app: %+v %v", app, ok)
	}
	c.YouTubeClientID, c.YouTubeClientSecret, c.YouTubeRedirectURI = "yt", "yt-secret", "https://pp.example/yt"
	app, ok = c.OAuthApp(domain.PlatformYouTube)
	if !ok || app.OAuthApp != (domain.OAuthApp{ClientID: "yt", ClientSecret: "yt-secret", RedirectURI: "https://pp.example/yt"}) ||
		app.ClientIDEnv != "YOUTUBE_CLIENT_ID" || app.RedirectEnv != "YOUTUBE_REDIRECT_URI" {
		t.Fatalf("got %+v %v", app, ok)
	}
	if _, ok = c.OAuthApp("UNKNOWN"); ok {
		t.Fatal("a platform without settings has no application")
	}
}
