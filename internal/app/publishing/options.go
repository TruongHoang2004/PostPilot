package publishing

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// optionRules returns the rules that read the options of a platform. A platform that is not registered, and one that
// takes no options, is a refusal.
func (s *Service) optionRules(platform domain.PlatformType) (domain.PostRules, *Error) {
	desc, ok := s.platforms.Describe(platform)
	if !ok || platform == "" {
		return nil, fail(http.StatusBadRequest, "platform_options: platform %q is not supported", string(platform))
	}
	rules := s.platforms.Rules(platform)
	if rules == nil {
		return nil, fail(http.StatusBadRequest, "platform_options: %s takes no options", desc.DisplayName)
	}
	return rules, nil
}

// checkOptionNames refuses options for a platform that takes none. Options for a platform without a target are fine:
// one draft may go to a part of its platforms.
func (s *Service) checkOptionNames(options domain.PlatformOptions) *Error {
	for _, platform := range slices.Sorted(maps.Keys(options)) {
		if _, ferr := s.optionRules(platform); ferr != nil {
			return ferr
		}
	}
	return nil
}

// draftOptions returns the options of a library item in the form of their platforms. Unfinished ones pass: an item is a
// draft. Those that are stored already pass too, because their platform may be switched off for the moment.
func (s *Service) draftOptions(options, stored domain.PlatformOptions) (domain.PlatformOptions, *Error) {
	out := make(domain.PlatformOptions, len(options))
	for _, platform := range slices.Sorted(maps.Keys(options)) {
		if was, ok := stored[platform]; ok && domain.SameOptions(options[platform], was) {
			out[platform] = was
			continue
		}
		rules, ferr := s.optionRules(platform)
		if ferr != nil {
			return nil, ferr
		}
		normal, err := rules.NormalizeOptions(options[platform])
		if err != nil {
			return nil, fail(http.StatusBadRequest, "%s", err.Error())
		}
		out[platform] = normal
	}
	return out, nil
}

// usableOptions leaves out the options of platforms that are switched off: scheduling a library item must not fail
// because of a platform it does not go to.
func (s *Service) usableOptions(options domain.PlatformOptions) domain.PlatformOptions {
	usable := options.Clone()
	maps.DeleteFunc(usable, func(platform domain.PlatformType, _ json.RawMessage) bool { return s.platforms.Rules(platform) == nil })
	return usable
}

// editedOptions looks at the options an edit of a post brings. A post has a platform, so no other one may be named.
// Options equal to the stored ones are no change: they are dropped from the patch, unchecked.
func (s *Service) editedOptions(post *domain.Post, patch *domain.PostPatch) *Error {
	if patch.PlatformOptions == nil {
		return nil
	}
	platform := domain.NormalizePlatform(post.Platform)
	for named := range *patch.PlatformOptions {
		if named != platform {
			return fail(http.StatusBadRequest, "platform_options may only name %s, the platform of this post", platform)
		}
	}
	raw, sent := (*patch.PlatformOptions)[platform]
	was, had := post.PlatformOptions[platform]
	if sent == had && domain.SameOptions(raw, was) {
		patch.PlatformOptions = nil
		return nil
	}
	rules, ferr := s.optionRules(platform)
	if ferr != nil {
		return ferr
	}
	if normal, err := rules.NormalizeOptions(raw); err == nil && domain.SameOptions(normal, was) {
		patch.PlatformOptions = nil // written differently only: with a space after the title, or left to the platform to fill in
	}
	return nil
}

// sameOptions reports whether a library item would give the post the options it has.
func (s *Service) sameOptions(item *domain.LibraryItem, post *domain.Post) bool {
	platform := domain.NormalizePlatform(post.Platform)
	own := item.PlatformOptions[platform]
	if rules := s.platforms.Rules(platform); rules != nil {
		if normal, err := rules.NormalizeOptions(own); err == nil {
			own = normal
		}
	}
	return domain.SameOptions(own, post.PlatformOptions[platform])
}
