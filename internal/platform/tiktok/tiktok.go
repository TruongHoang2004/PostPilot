// Package tiktok sends videos to TikTok accounts with the Content Posting API. A video goes into the inbox of the
// account, and its owner posts it in TikTok's app.
//
// Everything this package says about an answer is made of words it knows: what TikTok writes can repeat an address or a
// token.
package tiktok

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/platform/rest"
)

// Ensure compile-time conformance to the ports.
var (
	_ domain.PublisherPort    = (*Adapter)(nil)
	_ domain.OwnerPublisher   = (*Adapter)(nil)
	_ domain.PostRules        = (*Adapter)(nil)
	_ domain.ConnectorPort    = (*Adapter)(nil)
	_ domain.RefusalExplainer = (*Adapter)(nil)
	_ domain.TokenRefresher   = (*Adapter)(nil)
	_ domain.AccessRevoker    = (*Adapter)(nil)
	_ domain.PublisherError   = (*apiError)(nil)
	_ domain.LimitedError     = (*apiError)(nil)
	_ domain.OperatorError    = (*apiError)(nil)
)

// Adapter is the TikTok platform.
type Adapter struct {
	base string
	http *http.Client
	now  func() time.Time
}

// New builds the adapter. baseURL is for tests; "" means TikTok's own address. Tokens go there, so it has to be https.
func New(baseURL string) (*Adapter, error) {
	if baseURL == "" {
		baseURL = "https://open.tiktokapis.com"
	}
	if !rest.SafeAddress(baseURL) {
		return nil, errors.New("tiktok: the address must begin with https")
	}
	return &Adapter{base: strings.TrimRight(baseURL, "/"), http: rest.NewClient(), now: time.Now}, nil
}

// Platform returns the TIKTOK platform identifier.
func (a *Adapter) Platform() domain.PlatformType { return domain.PlatformTikTok }

// Describe declares TikTok accounts. TikTok fetches the files itself.
func (a *Adapter) Describe() domain.PlatformDescriptor {
	return domain.PlatformDescriptor{
		Platform:     domain.PlatformTikTok,
		DisplayName:  "TikTok",
		AccountNoun:  "Tài khoản",
		MediaTypes:   []string{domain.MediaTypeVideo, domain.MediaTypeReel},
		OwnMediaOnly: true,
		HasLimits:    true,
	}
}

// modeInbox leaves the text and everything else to the owner of the account, who posts the video in the app.
const modeInbox = "inbox"

// options are what only TikTok knows about a post.
type options struct {
	Mode string `json:"mode"`
}

func readOptions(raw json.RawMessage) (options, error) {
	var o options
	if err := domain.DecodeOptions(raw, &o); err != nil {
		return o, fmt.Errorf("TikTok options: %w", err)
	}
	switch o.Mode {
	case "":
		o.Mode = modeInbox
	case modeInbox:
	default:
		return o, errors.New("TikTok options: mode must be inbox")
	}
	return o, nil
}

// NormalizeOptions implements domain.PostRules. The mode is stored with every post, so that a later version can offer
// another one without a doubt about the old posts.
func (a *Adapter) NormalizeOptions(raw json.RawMessage) (json.RawMessage, error) {
	o, err := readOptions(raw)
	if err != nil {
		return nil, err
	}
	return json.Marshal(o)
}

// CheckPost implements domain.PostRules. TikTok gets no text in this mode, so every text is fine.
func (a *Adapter) CheckPost(draft domain.PostDraft) error {
	if _, err := readOptions(draft.Options); err != nil {
		return err
	}
	switch {
	case draft.LinkURL != "":
		return errors.New("TikTok takes no link")
	case len(draft.Media) != 1:
		return errors.New("TikTok takes exactly one video, without a cover")
	case !draft.Media[0].IsVideo():
		return errors.New("TikTok takes video files only")
	}
	return nil
}

// OwnerPublishes implements domain.OwnerPublisher.
func (a *Adapter) OwnerPublishes(raw json.RawMessage) bool {
	o, err := readOptions(raw)
	return err == nil && o.Mode == modeInbox
}
