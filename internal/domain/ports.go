package domain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// PublisherError abstracts errors returned by any social platform adapter (Facebook, LinkedIn, X, TikTok,...),
// enabling Core Domain & Worker to decide retry strategies or token invalidation without platform coupling.
type PublisherError interface {
	error
	ErrorCode() int
	Subcode() int
	IsRetryable() bool
	IsTokenInvalid() bool
	IsRateLimited() bool
}

// OperatorError is an optional part of a PublisherError: what operators read about it, in the words of the adapter; "" if
// it has none for this error. The text is shown as it is, so it is a fixed one and never quotes the platform.
type OperatorError interface {
	OperatorText() string
}

// ErrOutcomeUnknown: the adapter cannot tell whether the post is or will be public (a lost start, a handle the platform
// forgot). The post is not sent again without a person's decision.
var ErrOutcomeUnknown = errors.New("publication outcome unknown")

// NothingPublic marks an error after which the post cannot be public, because the publishing request was never made. It
// keeps the text and the type of the error.
func NothingPublic(err error) error {
	if err == nil {
		return nil
	}
	return nothingPublic{err}
}

type nothingPublic struct{ error }

func (e nothingPublic) Unwrap() error { return e.error }

// IsNothingPublic reports whether err was marked by NothingPublic.
func IsNothingPublic(err error) bool {
	var marked nothingPublic
	return errors.As(err, &marked)
}

// PublishStepOutcome records execution metrics and results of an individual API call to the target platform.
type PublishStepOutcome struct {
	Action         string
	RequestSummary string
	HTTPStatus     int
	RawResponse    string
	DurationMs     int64
	Error          error
	Stage          string // what operators read as the stage when this step fails; empty: the worker names it
}

// PublishHandle identifies a publication that is open at the platform. It holds bare values by name, e.g. publish_id and
// upload_url. The values are secrets: adapters keep them, and every other upload address or token, out of steps and
// errors.
type PublishHandle map[string]string

// PublishRequest contains standardized parameters for an adapter to execute publishing.
type PublishRequest struct {
	Channel     Channel
	AccessToken string
	Post        *Post
	// Handle is what an earlier call for this post saved. Empty: start a publication. Not empty: only ask about or
	// continue that one. A call with a Handle never starts another publication.
	Handle PublishHandle
	// OnlyAsk goes with a Handle: a person wants to know what became of the publication. Nothing is sent that could still
	// make it public.
	OnlyAsk bool
	// SaveHandle stores what identifies the publication, replacing what was stored. Call it before the first request that
	// can make the post public, and stop when it fails. If the platform names the publication only in its answer, call it
	// right after that answer.
	SaveHandle func(PublishHandle) error
	// OpenMedia reads one of the post's media files, named by its URL, from the offset to its end. Close the body. After
	// ErrMediaNotFound and ErrMediaChanged there is no use in trying again.
	OpenMedia func(ctx context.Context, url string, offset int64) (*MediaStream, error)
	// MediaAddress is where a platform can fetch one of the post's media files itself, named by its URL. The two differ:
	// this one follows a storage that has moved since the upload, and is new for every start, so that no cache answers with
	// an older file. Whether the file changes before the platform fetches it, nobody can tell here. ErrMediaNotFound as above.
	MediaAddress func(ctx context.Context, url string) (string, error)
}

// PublishResult contains the outcome after an adapter publishes a post to the target platform.
type PublishResult struct {
	// ExternalPostID says that the post is public now: nobody asks about it again. An id that is known while the platform
	// is still working belongs into the handle.
	ExternalPostID string
	// Steps are the calls to the platform, also those that failed. None: nothing was sent.
	Steps          []PublishStepOutcome
	FinalRateLimit RateLimitUsage
	// Remark is what operators should know about a post that is out, e.g. that the platform shows it to fewer people than
	// its author wanted. One line in their language, never a quote of the platform.
	Remark string

	// Only from adapters that save a handle:
	Pending            bool // the platform has everything and is still working
	HandedOver         bool // with Pending: it waits for the owner of the account, who has to post it there
	PublishedWithoutID bool // the platform confirms the post is out but gives no id (a private TikTok video)
	Dead               bool // the platform confirms this publication will never come out; the error says why
}

// CommentRequest asks an adapter to comment on an already published object.
type CommentRequest struct {
	Channel          Channel
	AccessToken      string
	ExternalObjectID string
	Message          string
	// PhotoURL is an optional public HTTPS image attached to the comment.
	PhotoURL string
}

// CommentResult is the outcome of a comment call.
type CommentResult struct {
	CommentID string
	Step      PublishStepOutcome
}

// CommenterPort is an optional capability of a publisher adapter: comment under a published post.
type CommenterPort interface {
	Comment(ctx context.Context, req CommentRequest) (*CommentResult, error)
}

// TokenHealthResult reflects credential validity and expiration on the target platform.
type TokenHealthResult struct {
	IsValid   bool
	ExpiresAt int64
	Scopes    []string
	Info      TokenInfo
	// AccountID and AccountName say which account the token acts on now, from adapters that learn it on the way. Another
	// id than that of the channel means that the channel has to be connected again.
	AccountID   string
	AccountName string
}

// TokenInfo is what verify-token shows about a token. The struct is closed on purpose: an adapter cannot pass a
// provider payload, which may hold a token, through to the response.
type TokenInfo struct {
	IsValid   bool     `json:"is_valid"`
	AppID     string   `json:"app_id"`
	Type      string   `json:"type"`
	ExpiresAt int64    `json:"expires_at"` // 0 = never expires
	Scopes    []string `json:"scopes"`
}

// PlatformDescriptor declares what a publishing platform is and can do. It is capability data only — never
// configuration, credentials or tenant data — because every workspace member can read it (GET /api/v1/platforms).
type PlatformDescriptor struct {
	Platform    PlatformType `json:"platform"`
	DisplayName string       `json:"display_name"` // e.g. "Facebook"
	AccountNoun string       `json:"account_noun"` // what one channel is called in operator text, e.g. "Page"
	MediaTypes  []string     `json:"media_types"`  // subset of the MediaType* constants
	Comments    bool         `json:"comments"`     // true iff the adapter implements CommenterPort
	// OwnMediaOnly: the platform publishes only files that were uploaded to PostPilot by the post's workspace.
	OwnMediaOnly bool `json:"own_media_only,omitempty"`
	// SendsFiles: publishing moves the files of a post through this process, which can take many minutes. Such posts have
	// a queue and workers of their own.
	SendsFiles bool `json:"-"`
	// AccountMoves: the account behind a token can become another one. It is looked at before each publication.
	AccountMoves bool `json:"-"`
	// HasLimits: errors of the adapter can carry a Limit. Only then the worker looks whether a post has to wait for one.
	HasLimits bool `json:"-"`
}

// SupportsMediaType reports whether the platform can publish the given (normalized) media type.
func (d PlatformDescriptor) SupportsMediaType(mediaType string) bool {
	return slices.Contains(d.MediaTypes, mediaType)
}

func (d PlatformDescriptor) clone() PlatformDescriptor {
	d.MediaTypes = slices.Clone(d.MediaTypes)
	return d
}

// PublisherPort is the Outbound Port contract implemented by each social platform adapter.
type PublisherPort interface {
	// Platform returns the platform identifier serviced by this adapter (e.g. FACEBOOK).
	Platform() PlatformType

	// Describe declares the platform's name, wording and capabilities.
	Describe() PlatformDescriptor

	// Publish executes post publishing to the target channel. Every call to the platform must appear as a step of the
	// result: a refused token is retried only when no step succeeded, so a missing step could post twice. After a step, an
	// error that is neither a PublisherError nor marked NothingPublic means that the post may be public.
	Publish(ctx context.Context, req PublishRequest) (*PublishResult, error)

	// VerifyToken checks the validity and scopes of the access token on the target platform.
	VerifyToken(ctx context.Context, accessToken string) (*TokenHealthResult, error)
}

// Permalinker is an optional capability of a publisher adapter: the public URL of a published post,
// shown in operator notices.
type Permalinker interface {
	PermalinkURL(channel Channel, externalPostID string) string
}

// OwnerPublisher is an optional capability of a publisher adapter. OwnerPublishes reports whether the platform keeps a post
// with these options until the owner of the account posts it there: such a post can be cancelled while its platform waits.
type OwnerPublisher interface {
	OwnerPublishes(options json.RawMessage) bool
}

// PublisherRegistry holds the publishing adapters of one process. It is immutable after construction,
// so it is safe for concurrent use.
type PublisherRegistry struct {
	publishers  map[PlatformType]PublisherPort
	descriptors map[PlatformType]PlatformDescriptor
}

// NewPublisherRegistry builds a registry from adapters whose descriptors are consistent with what they
// implement. It is all-or-nothing: any invalid adapter yields an error and no registry.
func NewPublisherRegistry(adapters ...PublisherPort) (*PublisherRegistry, error) {
	r := &PublisherRegistry{
		publishers:  make(map[PlatformType]PublisherPort, len(adapters)),
		descriptors: make(map[PlatformType]PlatformDescriptor, len(adapters)),
	}
	for i, a := range adapters {
		if a == nil {
			return nil, fmt.Errorf("publisher adapter %d is nil", i)
		}
		platform := NormalizePlatform(a.Platform())
		if _, dup := r.publishers[platform]; dup {
			return nil, fmt.Errorf("platform %s is registered twice", platform)
		}
		d := a.Describe().clone()
		if err := validateDescriptor(platform, d, a); err != nil {
			return nil, fmt.Errorf("platform %s: %w", platform, err)
		}
		r.publishers[platform], r.descriptors[platform] = a, d
	}
	return r, nil
}

func validateDescriptor(platform PlatformType, d PlatformDescriptor, a PublisherPort) error {
	if d.Platform != platform {
		return fmt.Errorf("descriptor names platform %q", d.Platform)
	}
	if d.DisplayName == "" {
		return errors.New("descriptor has no display name")
	}
	if d.AccountNoun == "" {
		return errors.New("descriptor has no account noun")
	}
	if len(d.MediaTypes) == 0 {
		return errors.New("descriptor supports no media type")
	}
	for i, m := range d.MediaTypes {
		if !isKnownMediaType(m) {
			return fmt.Errorf("descriptor has unknown media type %q", m)
		}
		if slices.Contains(d.MediaTypes[:i], m) {
			return fmt.Errorf("descriptor repeats media type %s", m)
		}
	}
	if _, ok := a.(CommenterPort); ok != d.Comments {
		return fmt.Errorf("descriptor declares comments=%t but the adapter implements CommenterPort=%t", d.Comments, ok)
	}
	if _, ok := a.(SharedQuota); ok && !d.HasLimits {
		return errors.New("descriptor declares no limits but the adapter implements SharedQuota")
	}
	return nil
}

// Get returns the adapter registered for the given platform.
func (r *PublisherRegistry) Get(platform PlatformType) (PublisherPort, error) {
	norm := NormalizePlatform(platform)
	adapter, ok := r.publishers[norm]
	if !ok {
		return nil, fmt.Errorf("no publisher adapter registered for platform %s", norm)
	}
	return adapter, nil
}

// Describe returns the descriptor of a registered platform.
func (r *PublisherRegistry) Describe(platform PlatformType) (PlatformDescriptor, bool) {
	d, ok := r.descriptors[NormalizePlatform(platform)]
	return d.clone(), ok
}

// Rules returns the platform's own rules for posts and their options; nil: it has none, or is not registered.
func (r *PublisherRegistry) Rules(platform PlatformType) PostRules {
	rules, _ := r.publishers[NormalizePlatform(platform)].(PostRules)
	return rules
}

// Platforms lists the registered descriptors sorted by platform; it is never nil.
func (r *PublisherRegistry) Platforms() []PlatformDescriptor {
	out := make([]PlatformDescriptor, 0, len(r.descriptors))
	for _, d := range r.descriptors {
		out = append(out, d.clone())
	}
	slices.SortFunc(out, func(a, b PlatformDescriptor) int { return strings.Compare(string(a.Platform), string(b.Platform)) })
	return out
}

// PicturePort is an optional capability of a publisher adapter: the URL of the platform's own preview
// image of a published object (used as the thumbnail source when PostPilot has no image of its own).
type PicturePort interface {
	PictureURL(ctx context.Context, accessToken, externalObjectID, mediaType string) (string, error)
}
