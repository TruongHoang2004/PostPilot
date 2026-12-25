// Package youtube publishes videos to YouTube channels with the YouTube Data API v3.
//
// Everything this package says about an answer is made of words it knows: what Google writes can repeat an address or a
// token.
package youtube

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/platform/rest"
)

// Ensure compile-time conformance to the ports.
var (
	_ domain.PublisherPort  = (*Adapter)(nil)
	_ domain.ConnectorPort  = (*Adapter)(nil)
	_ domain.TokenRefresher = (*Adapter)(nil)
	_ domain.AccessRevoker  = (*Adapter)(nil)
	_ domain.PostRules      = (*Adapter)(nil)
	_ domain.Permalinker    = (*Adapter)(nil)
	_ domain.SharedQuota    = (*Adapter)(nil)
	_ domain.PublisherError = (*apiError)(nil)
	_ domain.LimitedError   = (*apiError)(nil)
	_ domain.OperatorError  = (*apiError)(nil)
)

// Config are the settings of the platform. The application itself (client id and secret) comes with every call.
type Config struct {
	UploadsPerWorkspace int   // a day; all workspaces share the quota of PostPilot's Google project
	MaxVideoBytes       int64 // larger files are refused before anything is sent
	// For tests: other addresses than Google's, and what happens between two tries of a call instead of a pause.
	APIBaseURL   string
	OAuthBaseURL string
	Pause        func(context.Context, time.Duration) error
}

// Adapter is the YouTube platform.
type Adapter struct {
	cfg   Config
	http  *http.Client
	now   func() time.Time
	reply time.Duration // the longest wait for an answer
	stall time.Duration
}

// New builds the adapter. Tokens go to the configured addresses, so they have to be https.
func New(cfg Config) (*Adapter, error) {
	if cfg.APIBaseURL == "" {
		cfg.APIBaseURL = "https://www.googleapis.com"
	}
	if cfg.OAuthBaseURL == "" {
		cfg.OAuthBaseURL = "https://oauth2.googleapis.com"
	}
	cfg.APIBaseURL, cfg.OAuthBaseURL = strings.TrimRight(cfg.APIBaseURL, "/"), strings.TrimRight(cfg.OAuthBaseURL, "/")
	if !rest.SafeAddress(cfg.APIBaseURL) || !rest.SafeAddress(cfg.OAuthBaseURL) {
		return nil, errors.New("youtube: addresses must begin with https")
	}
	if cfg.UploadsPerWorkspace < 1 || cfg.MaxVideoBytes < 1 {
		return nil, errors.New("youtube: the limits must be positive")
	}
	if cfg.Pause == nil {
		cfg.Pause = pause
	}
	return &Adapter{cfg: cfg, http: rest.NewClient(), now: time.Now, reply: replyLimit, stall: stallLimit}, nil
}

func pause(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// Platform returns the YOUTUBE platform identifier.
func (a *Adapter) Platform() domain.PlatformType { return domain.PlatformYouTube }

// Describe declares YouTube channels. There is no switch for Shorts: YouTube makes one of a short upright video.
func (a *Adapter) Describe() domain.PlatformDescriptor {
	return domain.PlatformDescriptor{
		Platform:     domain.PlatformYouTube,
		DisplayName:  "YouTube",
		AccountNoun:  "Kênh",
		MediaTypes:   []string{domain.MediaTypeVideo, domain.MediaTypeReel},
		OwnMediaOnly: true,
		SendsFiles:   true,
		AccountMoves: true, // a Google account can get another channel, or several with another default
		HasLimits:    true,
	}
}

// PermalinkURL returns the page of a video. It also works for Shorts, and for private videos when their owner opens it.
func (a *Adapter) PermalinkURL(_ domain.Channel, videoID string) string {
	return "https://www.youtube.com/watch?v=" + videoID
}

// WorkspaceShare is the part of the daily upload quota one workspace may use.
func (a *Adapter) WorkspaceShare(now time.Time) (publications int, period string, ends time.Time) {
	day, ends := quotaDay(now)
	return a.cfg.UploadsPerWorkspace, day, ends
}

// pacific is the time zone of Google's quotas. Without time zone data the quota seems to start again an hour late in
// summer, which does no harm.
var pacific = func() *time.Location {
	if zone, err := time.LoadLocation("America/Los_Angeles"); err == nil {
		return zone
	}
	return time.FixedZone("PST", -8*60*60)
}()

// quotaDay returns the day of the quota and the midnight at which the next one starts.
func quotaDay(now time.Time) (day string, ends time.Time) {
	local := now.In(pacific)
	return local.Format(time.DateOnly), time.Date(local.Year(), local.Month(), local.Day()+1, 0, 0, 0, 0, pacific)
}
