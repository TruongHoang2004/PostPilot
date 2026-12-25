package worker

import (
	"context"
	"encoding/json"
	"errors"
	"html"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// A run with a publish handle works on a publication that is open at the platform. The handle's values are secrets: they
// are stored sealed, and secrets keeps them out of everything that is stored, logged, returned or sent.

var (
	// errHandleNotSaved is all an adapter learns when SaveHandle fails.
	errHandleNotSaved = errors.New("the publication could not be recorded")
	errNoHandle       = errors.New("the platform is working on the post, but nothing identifies the publication")
	errDead           = errors.New("the platform ended the publication")
)

// openHandle reads the handle stored on the post into the run.
func (p *Processor) openHandle(ctx context.Context, r *run) error {
	handle, err := p.creds.OpenHandle(ctx, r.post)
	if err != nil {
		return err
	}
	r.handle = handle
	r.secrets.add(handle)
	return nil
}

// call asks the adapter to start the publication, or to go on with the open one.
func (p *Processor) call(ctx context.Context, r *run, publisher domain.PublisherPort, token string) (*domain.PublishResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	handle, _ := splitHandle(r.handle)
	outcome, err := publisher.Publish(ctx, domain.PublishRequest{Channel: r.channel, AccessToken: token, Post: r.post,
		Handle: handle, OnlyAsk: r.onlyAsk, SaveHandle: p.saveHandle(ctx, r), OpenMedia: p.openMedia(r), MediaAddress: p.mediaAddress(r)})
	return r.secrets.cleanResult(outcome), r.secrets.cleanError(err)
}

// saveHandle is PublishRequest.SaveHandle of a run. It also works after the run has been cut: a handle that is lost
// means a post nobody can ask about.
func (p *Processor) saveHandle(ctx context.Context, r *run) func(domain.PublishHandle) error {
	return func(handle domain.PublishHandle) error {
		known, kept := splitHandle(r.handle)
		if len(handle) > 0 && !r.unsaved && maps.Equal(known, handle) {
			return nil // it is stored, and the publication has not gone on
		}
		if len(handle) > 0 { // an empty one is refused below
			maps.Copy(kept, handle)
			handle = kept
		}
		return p.storeHandle(ctx, r, handle)
	}
}

func (p *Processor) storeHandle(ctx context.Context, r *run, handle domain.PublishHandle) error {
	r.secrets.add(handle)
	sealed, err := p.creds.SealHandle(ctx, r.post, handle)
	if err == nil {
		storing, cancel := p.outliving(ctx)
		defer cancel()
		err = persist(storing, func(ctx context.Context) error {
			return p.store.SavePublishHandle(ctx, r.post.ID, r.id, sealed)
		})
	}
	if err != nil {
		r.unsaved = true
		p.logger.Error("Could not store the publish handle", "post_id", r.post.ID, "error", err)
		return errHandleNotSaved
	}
	r.handle, r.moved, r.unsaved = handle, true, false
	return nil
}

// secrets are the handle values of a run in every spelling an answer or an error may repeat them in.
type secrets struct{ spellings []string }

// minSecretPart is the length from which a part of an address counts as a secret: shorter ones are ordinary words.
const minSecretPart = 12

func (s *secrets) add(handle domain.PublishHandle) {
	for _, value := range handle {
		for _, part := range secretParts(value) {
			for _, spelling := range spellings(part) {
				if spelling != "" && !slices.Contains(s.spellings, spelling) {
					s.spellings = append(s.spellings, spelling)
				}
			}
		}
	}
	// Longest first: one value may be part of another.
	slices.SortFunc(s.spellings, func(a, b string) int { return len(b) - len(a) })
}

// secretParts are the value itself and, of an address, what may give access without the rest: the path with its query,
// long path segments and long query values, both as they are written and decoded.
func secretParts(value string) []string {
	parts := []string{value}
	address, err := url.Parse(value)
	if err != nil || address.Host == "" {
		return parts
	}
	written := strings.Split(address.EscapedPath(), "/")
	for _, pair := range strings.Split(address.RawQuery, "&") {
		_, value, _ := strings.Cut(pair, "=")
		written = append(written, value)
	}
	candidates := append(written, address.RequestURI(), address.RawQuery)
	for _, part := range written {
		if decoded, err := url.PathUnescape(part); err == nil {
			candidates = append(candidates, decoded)
		}
		if decoded, err := url.QueryUnescape(part); err == nil {
			candidates = append(candidates, decoded)
		}
	}
	for _, part := range candidates {
		if len(part) >= minSecretPart {
			parts = append(parts, part)
		}
	}
	return parts
}

func spellings(value string) []string {
	quoted, _ := json.Marshal(value)
	var plain strings.Builder
	encoder := json.NewEncoder(&plain)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(value)
	inQuery, inPath := url.QueryEscape(value), url.PathEscape(value)
	return []string{value, inQuery, inPath, lowerEscapes(inQuery), lowerEscapes(inPath), html.EscapeString(value),
		strings.Trim(string(quoted), `"`), strings.Trim(strings.TrimSpace(plain.String()), `"`), strings.ReplaceAll(value, "/", `\/`)}
}

var percentEscape = regexp.MustCompile("%[0-9A-F]{2}")

// lowerEscapes spells %2F as %2f.
func lowerEscapes(escaped string) string {
	return percentEscape.ReplaceAllStringFunc(escaped, strings.ToLower)
}

func (s *secrets) clean(text string) string {
	for _, spelling := range s.spellings {
		text = strings.ReplaceAll(text, spelling, "[redacted]")
	}
	return text
}

func (s *secrets) cleanResult(outcome *domain.PublishResult) *domain.PublishResult {
	if outcome == nil || len(s.spellings) == 0 {
		return outcome
	}
	cleaned := *outcome
	cleaned.Remark = s.clean(outcome.Remark)
	cleaned.Steps = slices.Clone(outcome.Steps)
	for i := range cleaned.Steps {
		step := &cleaned.Steps[i]
		step.Action, step.Stage = s.clean(step.Action), s.clean(step.Stage)
		step.RequestSummary, step.RawResponse = s.clean(step.RequestSummary), s.clean(step.RawResponse)
		step.Error = s.cleanError(step.Error)
	}
	return &cleaned
}

// cleanError keeps the type of the error: errors.As and errors.Is see the original. Only its texts are replaced.
func (s *secrets) cleanError(err error) error {
	if err == nil || len(s.spellings) == 0 {
		return err
	}
	cleaned := cleanedError{error: err, text: s.clean(err.Error()), operators: s.clean(operatorText(err))}
	cleaned.reason = cleaned.text
	var r interface{ Reason() string }
	if errors.As(err, &r) {
		cleaned.reason = s.clean(r.Reason())
	}
	return cleaned
}

type cleanedError struct {
	error
	text, reason, operators string
}

func (e cleanedError) Error() string        { return e.text }
func (e cleanedError) Reason() string       { return e.reason }
func (e cleanedError) OperatorText() string { return e.operators }
func (e cleanedError) Unwrap() error        { return e.error }
