package domain

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"reflect"
	"strings"
	"unicode"
)

// PlatformOptions are what only one platform knows about a post, by platform, in the form its adapter has normalised.
type PlatformOptions map[PlatformType]json.RawMessage

// Clone copies the map; without options it is nil.
func (o PlatformOptions) Clone() PlatformOptions {
	if len(o) == 0 {
		return nil
	}
	return maps.Clone(o)
}

// Only returns the options of one platform; nil: there are none.
func (o PlatformOptions) Only(platform PlatformType) PlatformOptions {
	raw, ok := o[NormalizePlatform(platform)]
	if !ok {
		return nil
	}
	return PlatformOptions{NormalizePlatform(platform): raw}
}

// youtubeTitle is the title of the video on YouTube: the name people know a post by that has no text.
func (o PlatformOptions) youtubeTitle() string {
	var own struct {
		Title string `json:"title"`
	}
	_ = json.Unmarshal(o[PlatformYouTube], &own)
	return own.Title
}

// SameOptions compares the options of one platform by value: the database keeps neither spelling nor order of the fields.
func SameOptions(a, b json.RawMessage) bool {
	x, okX := optionsValue(a)
	y, okY := optionsValue(b)
	return okX && okY && reflect.DeepEqual(x, y)
}

func optionsValue(raw json.RawMessage) (value any, ok bool) {
	if len(raw) == 0 {
		return nil, true
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	err := decoder.Decode(&value)
	return value, err == nil
}

// PostRules is an optional adapter capability: the options of the platform, and its own limits for a post. A platform
// without it takes no options, and every post within its media types.
//
// The errors are shown to the author: they quote nothing but what the author has sent.
type PostRules interface {
	// NormalizeOptions checks options as a client has sent them and returns the form to store. Unknown fields and wrong
	// values are errors, missing ones are not: a library item is a draft.
	NormalizeOptions(raw json.RawMessage) (json.RawMessage, error)
	// CheckPost says why the platform would not take the post; nil: it would.
	CheckPost(draft PostDraft) error
}

// PostDraft is a post as its platform would get it. Media holds the files behind its URLs, in their order, if the
// platform takes only files uploaded to PostPilot.
type PostDraft struct {
	Content   string
	LinkURL   string
	MediaType string
	Media     []MediaAsset
	Options   json.RawMessage
}

// maxOptions is the largest size of the options of one post, as they are sent.
const maxOptions = 16 << 10

// DecodeOptions reads the options of one platform into a struct. Unknown fields and more than one value are errors;
// nothing at all and null are empty options.
func DecodeOptions(raw json.RawMessage, into any) error {
	if len(raw) > maxOptions {
		return fmt.Errorf("larger than %d KiB", maxOptions>>10)
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	if raw[0] != '{' {
		return errors.New("must be a JSON object")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(into); err != nil {
		return optionsError(err)
	}
	if _, err := decoder.Token(); err != io.EOF {
		return errors.New("must be one JSON object")
	}
	return nil
}

// CleanLine makes one line of a text an author has typed: no line breaks, no other control characters and no spaces at
// its ends. PostgreSQL would refuse a NUL.
func CleanLine(text string) string {
	return strings.Join(strings.FieldsFunc(text, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }), " ")
}

// optionsError names the field and nothing that belongs to Go.
func optionsError(err error) error {
	var wrong *json.UnmarshalTypeError
	if errors.As(err, &wrong) && wrong.Field != "" {
		return fmt.Errorf("%s has the wrong type", wrong.Field)
	}
	if name, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
		return fmt.Errorf("unknown field %s", name)
	}
	return errors.New("not valid JSON")
}
