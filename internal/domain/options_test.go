package domain

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSameOptions(t *testing.T) {
	for name, c := range map[string]struct {
		a, b string
		want bool
	}{
		"spelling and order":     {`{"title":"a","n":1}`, ` { "n" : 1, "title" : "\u0061" } `, true},
		"value":                  {`{"title":"a"}`, `{"title":"b"}`, false},
		"type":                   {`{"n":1}`, `{"n":"1"}`, false},
		"large numbers":          {`{"n":9007199254740993}`, `{"n":9007199254740992}`, false},
		"a field more":           {`{}`, `{"title":""}`, false},
		"none and none":          {``, ``, true},
		"none and empty":         {``, `{}`, false},
		"what cannot be read":    {`{`, `{`, false},
		"unreadable on one side": {`{}`, `{`, false},
	} {
		if SameOptions(json.RawMessage(c.a), json.RawMessage(c.b)) != c.want || SameOptions(json.RawMessage(c.b), json.RawMessage(c.a)) != c.want {
			t.Errorf("%s: want %v", name, c.want)
		}
	}
}

func TestDecodeOptions(t *testing.T) {
	for name, c := range map[string]struct{ raw, want string }{
		"fields":           {` {"title":"a","n":2} `, ""},
		"nothing":          {``, ""},
		"null":             {`null`, ""},
		"unknown field":    {`{"titel":"a"}`, `unknown field "titel"`},
		"wrong type":       {`{"n":"two"}`, "n has the wrong type"},
		"a list":           {`[]`, "must be a JSON object"},
		"two values":       {`{} {}`, "must be one JSON object"},
		"cut off":          {`{"title":`, "not valid JSON"},
		"as much as fits":  {`{"title":"` + strings.Repeat("a", maxOptions-12) + `"}`, ""},
		"too much":         {`{"title":"` + strings.Repeat("a", maxOptions) + `"}`, "larger than 16 KiB"},
		"nothing of Go":    {`{"n":1.5}`, "n has the wrong type"},
		"text of a string": {`"title"`, "must be a JSON object"},
	} {
		var into struct {
			Title string `json:"title"`
			N     int    `json:"n"`
		}
		got := ""
		if err := DecodeOptions(json.RawMessage(c.raw), &into); err != nil {
			got = err.Error()
		}
		if got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

func TestCleanLine(t *testing.T) {
	for raw, want := range map[string]string{
		"  Món\tngon \n cuối tuần\u2028": "Món ngon cuối tuần",
		"a\x00b":                         "a b",
		" \u00a0 ":                       "",
	} {
		if got := CleanLine(raw); got != want {
			t.Errorf("CleanLine(%q) = %q, want %q", raw, got, want)
		}
	}
}

type ruledPublisher struct{ describedPublisher }

func (ruledPublisher) NormalizeOptions(raw json.RawMessage) (json.RawMessage, error) { return raw, nil }
func (ruledPublisher) CheckPost(PostDraft) error                                     { return nil }

func TestRulesOfAPlatform(t *testing.T) {
	registry, err := NewPublisherRegistry(stubPublisher{PlatformFacebook}, ruledPublisher{described(nil)})
	if err != nil {
		t.Fatal(err)
	}
	if registry.Rules(PlatformTikTok) == nil || registry.Rules(PlatformFacebook) != nil || registry.Rules(PlatformTwitter) != nil {
		t.Error("only the adapter with rules has them, and a platform that is not registered has none")
	}
}

func TestOptionsOfOnePlatform(t *testing.T) {
	all := PlatformOptions{PlatformYouTube: json.RawMessage(`{"title":"a"}`), PlatformTikTok: json.RawMessage(`{}`)}
	if got := all.Only(PlatformYouTube); len(got) != 1 || string(got[PlatformYouTube]) != `{"title":"a"}` {
		t.Errorf("YouTube: %v", got)
	}
	if got := all.Only(PlatformFacebook); got != nil {
		t.Errorf("Facebook has none: %v", got)
	}
	copied := all.Clone()
	delete(copied, PlatformTikTok)
	if len(all) != 2 || PlatformOptions(nil).Clone() != nil || (PlatformOptions{}).Clone() != nil {
		t.Error("a clone is not a copy")
	}
}
