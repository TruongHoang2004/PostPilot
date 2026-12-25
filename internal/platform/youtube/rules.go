package youtube

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf16"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

const (
	maxTitle       = 100  // characters, counted like the studio and YouTube's own page do
	maxDescription = 5000 // bytes
)

// options are what only YouTube knows about a post. Nothing has a default: a missing privacy would be public at YouTube,
// and made for kids is a legal statement of the author.
type options struct {
	Title       string `json:"title,omitempty"`
	Privacy     string `json:"privacy,omitempty"`
	MadeForKids *bool  `json:"made_for_kids,omitempty"`
	// SyntheticMedia tells viewers that realistic content was altered or made with AI.
	SyntheticMedia bool `json:"synthetic_media,omitempty"`
}

func readOptions(raw json.RawMessage) (options, error) {
	var o options
	if err := domain.DecodeOptions(raw, &o); err != nil {
		return o, fmt.Errorf("YouTube options: %w", err)
	}
	o.Title = domain.CleanLine(o.Title)
	switch {
	case len(utf16.Encode([]rune(o.Title))) > maxTitle:
		return o, fmt.Errorf("YouTube options: title must be at most %d characters", maxTitle)
	case strings.ContainsAny(o.Title, "<>"):
		return o, errors.New("YouTube options: title cannot contain < or >")
	}
	switch o.Privacy {
	case "", "public", "unlisted", "private":
	default:
		return o, errors.New("YouTube options: privacy must be public, unlisted or private")
	}
	return o, nil
}

// NormalizeOptions implements domain.PostRules.
func (a *Adapter) NormalizeOptions(raw json.RawMessage) (json.RawMessage, error) {
	o, err := readOptions(raw)
	if err != nil {
		return nil, err
	}
	return json.Marshal(o)
}

// CheckPost implements domain.PostRules.
func (a *Adapter) CheckPost(draft domain.PostDraft) error {
	if _, err := checkText(draft.Content, draft.LinkURL, draft.Options); err != nil {
		return err
	}
	switch {
	case len(draft.Media) != 1:
		return errors.New("YouTube takes exactly one video, without a cover")
	case !draft.Media[0].IsVideo():
		return errors.New("YouTube takes video files only")
	}
	return nil
}

// checkText checks everything but the file, and returns the complete options.
func checkText(description, link string, raw json.RawMessage) (options, error) {
	o, err := readOptions(raw)
	switch {
	case err != nil:
		return o, err
	case o.Title == "":
		return o, errors.New("YouTube needs a title (platform_options.YOUTUBE.title)")
	case o.Privacy == "":
		return o, errors.New("YouTube needs a privacy: public, unlisted or private (platform_options.YOUTUBE.privacy)")
	case o.MadeForKids == nil:
		return o, errors.New("YouTube needs to know whether the video is made for kids (platform_options.YOUTUBE.made_for_kids)")
	case link != "":
		return o, errors.New("YouTube takes no separate link; put it into the text")
	case len(description) > maxDescription:
		return o, fmt.Errorf("the text is too long for YouTube: at most %d bytes", maxDescription)
	case strings.ContainsAny(description, "<>"):
		return o, errors.New("the text cannot contain < or > on YouTube")
	}
	return o, nil
}
