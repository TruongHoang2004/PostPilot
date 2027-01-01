// Package credentials is the only place that turns a stored channel credential into a usable access token. It refreshes
// expiring tokens before use, once across processes, and never loses a refresh token the platform has rotated. It also
// seals and opens the publish handles of posts.
//
// Errors carry fixed texts that are safe to store and show; provider errors stay inside.
package credentials

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/crypto"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// expiryMargin is how long before its expiry an access token is refreshed.
const expiryMargin = 5 * time.Minute

var (
	// ErrChannelDisconnected: the refresh token no longer works, or acts on another account. The channel is EXPIRED until it
	// is reconnected.
	ErrChannelDisconnected = errors.New("channel credential was rejected; reconnect the account")
	// ErrAccountChanged: the token acts on another account than the one that was connected.
	ErrAccountChanged = fmt.Errorf("the token belongs to another account now: %w", ErrChannelDisconnected)
	// ErrNotRevoked: the platform may still accept what PostPilot held of a channel that is gone.
	ErrNotRevoked = errors.New("access could not be revoked")
	// ErrCredentialUnavailable: no usable token right now, but the channel is still connected. Trying later may help.
	ErrCredentialUnavailable = errors.New("channel credential could not be refreshed")
	// ErrOtherAccount: the token acts on another account, but the channel could not be disconnected, or was connected again
	// meanwhile. Nothing may be sent with this token.
	ErrOtherAccount = fmt.Errorf("the token belongs to another account: %w", ErrCredentialUnavailable)
	// ErrPlatformNotConfigured: this process cannot refresh tokens of the platform. Trying later does not help.
	ErrPlatformNotConfigured = errors.New("platform is not configured")
	// ErrHandleUnreadable: the publish handle of a post does not decrypt, usually because of another TOKEN_ENCRYPTION_KEY.
	ErrHandleUnreadable = errors.New("publish handle could not be decrypted")
)

// CorruptError: the access token of a channel without refresh token does not decrypt. Its text is the cipher error,
// which never holds a token.
type CorruptError struct{ cause error }

func (e *CorruptError) Error() string { return e.cause.Error() }
func (e *CorruptError) Unwrap() error { return e.cause }

// Store is the part of database.Store this package needs.
type Store interface {
	RefreshChannelCredential(ctx context.Context, channelID string, lockTimeout time.Duration, fn func(domain.ChannelCredential) (domain.CredentialChange, error)) (domain.ChannelCredential, error)
}

// AppLookup returns the platform application tokens are refreshed with.
type AppLookup func(platform domain.PlatformType) (domain.OAuthApp, bool)

// Limits bound what refreshing may cost.
type Limits struct {
	Refresh  time.Duration // one provider call; the store allows 15 s for the call and the write together
	Lock     time.Duration // waiting for another process or goroutine that refreshes the same channel
	Slot     time.Duration // waiting for one of Slots
	Slots    int           // refreshes at once in this process; each one holds a database connection
	Interval time.Duration // at most one provider call per channel within it, whatever the outcome
}

// DefaultLimits are the production limits.
var DefaultLimits = Limits{Refresh: 10 * time.Second, Lock: 15 * time.Second, Slot: 15 * time.Second, Slots: 4, Interval: 30 * time.Second}

// Service hands out access tokens. One instance serves a whole process.
type Service struct {
	store    Store
	cipher   *crypto.TokenCipher
	registry *domain.PublisherRegistry
	apps     AppLookup
	logger   *slog.Logger
	now      func() time.Time
	limits   Limits
	slots    chan struct{}

	mu       sync.Mutex
	attempts map[string]attempt // channel id -> last provider call of this process
	turns    map[string]*turn   // channel id -> callers of this process that want to refresh it
	closing  bool
	running  int           // provider calls whose answer is not stored yet
	idle     chan struct{} // closed when running drops to 0 while Close waits
}

// turn lets one caller per channel compete for a slot, so a crowd on one channel cannot take the slots of others.
type turn struct {
	taken chan struct{} // one place
	users int
}

type attempt struct {
	at        time.Time
	refreshed bool
}

// New builds the service.
func New(store Store, cipher *crypto.TokenCipher, registry *domain.PublisherRegistry, apps AppLookup, logger *slog.Logger) *Service {
	if registry == nil || apps == nil {
		panic("credentials.New: nil registry or app lookup")
	}
	s := &Service{store: store, cipher: cipher, registry: registry, apps: apps, logger: logger, now: time.Now, attempts: map[string]attempt{}, turns: map[string]*turn{}}
	return s.WithLimits(DefaultLimits)
}

// WithClock replaces the clock. Call it before the service is used.
func (s *Service) WithClock(now func() time.Time) *Service {
	s.now = now
	return s
}

// WithLimits replaces the limits. Call it before the service is used.
func (s *Service) WithLimits(l Limits) *Service {
	s.limits, s.slots = l, make(chan struct{}, l.Slots)
	return s
}

// SealRefreshToken encrypts a refresh token for storage on one channel. It decrypts nowhere else.
func (s *Service) SealRefreshToken(organizationID string, platform domain.PlatformType, externalID, token string) (string, error) {
	return s.cipher.EncryptBound(token, refreshBinding(organizationID, platform, externalID))
}

func refreshBinding(organizationID string, platform domain.PlatformType, externalID string) string {
	// A client may spell the workspace id in upper case; the database always returns lower case.
	return crypto.Binding("refresh_token", strings.ToLower(organizationID), string(platform), externalID)
}

// SealHandle encrypts what identifies the open publication of a post, for storage on that post. It decrypts nowhere else.
func (s *Service) SealHandle(ctx context.Context, post *domain.Post, handle domain.PublishHandle) (string, error) {
	binding, err := handleBinding(ctx, post)
	if err != nil {
		return "", err
	}
	if len(handle) == 0 {
		return "", errors.New("empty publish handle")
	}
	raw, err := json.Marshal(handle)
	if err != nil {
		return "", err
	}
	return s.cipher.EncryptBound(string(raw), binding)
}

// OpenHandle decrypts the handle stored on a post; nil when it has none.
func (s *Service) OpenHandle(ctx context.Context, post *domain.Post) (domain.PublishHandle, error) {
	if !post.HasPublishHandle() {
		return nil, nil
	}
	binding, err := handleBinding(ctx, post)
	if err != nil {
		return nil, err
	}
	raw, err := s.cipher.DecryptBound(post.EncryptedPublishHandle, binding)
	var handle domain.PublishHandle
	if err == nil {
		err = json.Unmarshal([]byte(raw), &handle)
	}
	if err != nil || len(handle) == 0 {
		return nil, ErrHandleUnreadable // the cause could quote the plain text
	}
	return handle, nil
}

func handleBinding(ctx context.Context, post *domain.Post) (string, error) {
	org := domain.TenantFromContext(ctx).OrganizationID
	if org == "" || !strings.EqualFold(post.OrganizationID, org) {
		return "", domain.ErrPostNotFound
	}
	return crypto.Binding("publish_handle", strings.ToLower(org), strings.ToLower(post.ID)), nil
}

// AccessToken returns a token the caller can use now, refreshing it when it is due. The credential it ends up with is
// also written into channel.
func (s *Service) AccessToken(ctx context.Context, channel *domain.Channel) (string, error) {
	if !ownedBy(ctx, channel) {
		return "", domain.ErrChannelNotFound
	}
	if !channel.HasRefreshToken() {
		token, err := s.cipher.Decrypt(channel.EncryptedAccessToken)
		if err != nil {
			return "", &CorruptError{err}
		}
		return token, nil
	}
	if !disconnected(channel.TokenStatus) && !s.due(channel.TokenExpiresAt) {
		if token, err := s.cipher.Decrypt(channel.EncryptedAccessToken); err == nil {
			return token, nil
		}
	}
	return s.refresh(ctx, channel, "")
}

// Renew returns another token after the platform refused the one in channel, although it was not due. It is meant for
// channels with a refresh token only.
func (s *Service) Renew(ctx context.Context, channel *domain.Channel) (string, error) {
	if !ownedBy(ctx, channel) {
		return "", domain.ErrChannelNotFound
	}
	if !channel.HasRefreshToken() {
		return "", ErrCredentialUnavailable
	}
	return s.refresh(ctx, channel, channel.EncryptedAccessToken)
}

// Verify checks token, which AccessToken returned for channel, with the platform. A token the platform refuses is
// renewed and checked once more. It returns nil when the channel works, ErrChannelDisconnected when it has to be
// reconnected, ErrOtherAccount when only this token must not be used, and ErrCredentialUnavailable when nothing can be
// said. For channels with a refresh token only.
func (s *Service) Verify(ctx context.Context, channel *domain.Channel, publisher domain.PublisherPort, token string) (*domain.TokenHealthResult, error) {
	for renewed := false; ; renewed = true {
		health, err := publisher.VerifyToken(ctx, token)
		var refused domain.PublisherError
		switch {
		case err == nil && health != nil && health.IsValid && health.AccountID != "" && health.AccountID != channel.ExternalID:
			return nil, s.leaveAccount(ctx, channel)
		case err == nil && health != nil && health.IsValid:
			return health, nil
		case err != nil && !(errors.As(err, &refused) && refused.IsTokenInvalid()), err == nil && health == nil:
			return nil, ErrCredentialUnavailable
		case renewed:
			s.logger.Error("Platform refuses a token it has just issued", "channel_id", channel.ID, "platform", channel.Platform)
			return nil, ErrCredentialUnavailable
		}
		if token, err = s.Renew(ctx, channel); err != nil {
			return nil, err
		}
	}
}

// leaveAccount disconnects a channel whose credential acts on another account.
func (s *Service) leaveAccount(ctx context.Context, channel *domain.Channel) error {
	row, err := s.store.RefreshChannelCredential(ctx, channel.ID, s.limits.Lock, func(row domain.ChannelCredential) (domain.CredentialChange, error) {
		if row.EncryptedRefreshToken != channel.EncryptedRefreshToken { // connected again meanwhile
			return domain.CredentialChange{Action: domain.CredentialKeep}, nil
		}
		return domain.CredentialChange{Action: domain.CredentialDisconnect}, nil
	})
	if err != nil || !disconnected(row.TokenStatus) {
		return ErrOtherAccount
	}
	s.logger.Warn("Channel disconnected: its credential acts on another account", "channel_id", channel.ID, "platform", channel.Platform)
	channel.TokenStatus = row.TokenStatus
	return ErrAccountChanged
}

// Revoke takes back PostPilot's access to a channel that has been removed. removed is its last credential. Nobody could try
// again, so it goes on when the caller has gone, and while the process is shutting down.
func (s *Service) Revoke(ctx context.Context, removed domain.ChannelCredential) error {
	refresher, app, ok := s.refresher(removed.Platform)
	revoker, can := refresher.(domain.AccessRevoker)
	refresh, err := s.cipher.DecryptBound(removed.EncryptedRefreshToken, refreshBinding(removed.OrganizationID, removed.Platform, removed.ExternalID))
	if !ok || !can || err != nil {
		s.notRevoked(removed, "this process cannot")
		return ErrNotRevoked
	}
	s.mu.Lock()
	s.running++
	s.mu.Unlock()
	defer s.finish()
	held := domain.TokenGrant{RefreshToken: refresh}
	if removed.AccessExpiresAt != nil {
		held.ExpiresAt = *removed.AccessExpiresAt
	}
	held.AccessToken, _ = s.cipher.Decrypt(removed.EncryptedAccessToken) // the refresh token is enough
	calling, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.limits.Refresh)
	defer cancel()
	if err := revoker.Revoke(calling, app, held); err != nil {
		s.notRevoked(removed, "the platform did not confirm it")
		return ErrNotRevoked
	}
	return nil
}

// Close stops new provider calls and waits until the answers of running ones are stored, or ctx ends. Only Revoke still
// begins after that; another Close waits for it.
func (s *Service) Close(ctx context.Context) error {
	s.mu.Lock()
	s.closing = true
	if s.running == 0 {
		s.mu.Unlock()
		return nil
	}
	if s.idle == nil {
		s.idle = make(chan struct{})
	}
	idle := s.idle
	s.mu.Unlock()
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func ownedBy(ctx context.Context, channel *domain.Channel) bool {
	org := domain.TenantFromContext(ctx).OrganizationID
	return org != "" && channel.OrganizationID == org
}

func disconnected(status string) bool {
	return status == domain.TokenStatusExpired || status == domain.TokenStatusRevoked
}

// due reports whether an access token has to be refreshed before use. An unknown expiry counts as due.
func (s *Service) due(expires *time.Time) bool {
	return expires == nil || !expires.After(s.now().Add(expiryMargin))
}

// refresh goes through the credential lock. refused is the encrypted access token the platform did not accept, or "".
func (s *Service) refresh(ctx context.Context, channel *domain.Channel, refused string) (string, error) {
	// The slot comes before the transaction, so waiting for a slot costs no connection.
	wait := time.NewTimer(s.limits.Slot)
	defer wait.Stop()
	leave, ok := s.takeTurn(ctx, channel.ID, wait.C)
	if !ok {
		s.report(channel, "still waiting for another refresh of this channel")
		return "", ErrCredentialUnavailable
	}
	defer leave()
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	case <-ctx.Done():
		return "", ErrCredentialUnavailable
	case <-wait.C:
		s.report(channel, "too many refreshes at once")
		return "", ErrCredentialUnavailable
	}

	called := false
	defer func() {
		if called {
			s.finish() // only now is the answer stored
		}
	}()
	row, err := s.store.RefreshChannelCredential(ctx, channel.ID, s.limits.Lock, func(row domain.ChannelCredential) (domain.CredentialChange, error) {
		return s.decide(ctx, row, refused, &called)
	})
	switch {
	case errors.Is(err, domain.ErrChannelNotFound), errors.Is(err, ErrCredentialUnavailable), errors.Is(err, ErrPlatformNotConfigured):
		return "", err
	case err != nil && called:
		s.logger.Error("Refreshed channel credential could not be stored; the account may have to be reconnected", "channel_id", channel.ID, "platform", channel.Platform)
		return "", ErrCredentialUnavailable
	case err != nil:
		s.report(channel, "storage failed or the lock was busy")
		return "", ErrCredentialUnavailable
	}
	channel.TokenStatus = row.TokenStatus
	channel.EncryptedAccessToken, channel.TokenExpiresAt = row.EncryptedAccessToken, row.AccessExpiresAt
	channel.EncryptedRefreshToken, channel.RefreshTokenExpiresAt = row.EncryptedRefreshToken, row.RefreshExpiresAt
	if ctx.Err() != nil {
		return "", ErrCredentialUnavailable
	}
	if disconnected(row.TokenStatus) {
		return "", ErrChannelDisconnected
	}
	token, err := s.cipher.Decrypt(row.EncryptedAccessToken)
	if err != nil {
		return "", &CorruptError{err}
	}
	return token, nil
}

// takeTurn waits until no other caller of this process is refreshing the channel.
func (s *Service) takeTurn(ctx context.Context, channelID string, timeout <-chan time.Time) (leave func(), ok bool) {
	s.mu.Lock()
	t := s.turns[channelID]
	if t == nil {
		t = &turn{taken: make(chan struct{}, 1)}
		s.turns[channelID] = t
	}
	t.users++
	s.mu.Unlock()
	done := func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if t.users--; t.users == 0 {
			delete(s.turns, channelID)
		}
	}
	select {
	case t.taken <- struct{}{}:
		return func() { <-t.taken; done() }, true
	case <-ctx.Done():
	case <-timeout:
	}
	done()
	return nil, false
}

// decide runs under the credential lock. Everything it judges comes from row, never from the caller's older copy.
func (s *Service) decide(ctx context.Context, row domain.ChannelCredential, refused string, called *bool) (domain.CredentialChange, error) {
	keep := domain.CredentialChange{Action: domain.CredentialKeep}
	if disconnected(row.TokenStatus) || row.EncryptedRefreshToken == "" {
		return keep, nil
	}
	now := s.now()
	last, recent := s.lastAttempt(row.ChannelID, now)
	if refused == "" || row.EncryptedAccessToken != refused {
		if _, err := s.cipher.Decrypt(row.EncryptedAccessToken); err == nil {
			// Renewed by another process or a reconnect, or by this process a moment ago (then a lifetime that is
			// unknown or shorter than the margin does not make it due again).
			stillValid := row.AccessExpiresAt == nil || row.AccessExpiresAt.After(now)
			if !s.due(row.AccessExpiresAt) || recent && last.refreshed && stillValid {
				return keep, nil
			}
		}
	}
	if row.RefreshExpiresAt != nil && !row.RefreshExpiresAt.After(now) {
		s.reportRow(row, "refresh token expired")
		return domain.CredentialChange{Action: domain.CredentialDisconnect}, nil
	}
	refreshToken, err := s.cipher.DecryptBound(row.EncryptedRefreshToken, refreshBinding(row.OrganizationID, row.Platform, row.ExternalID))
	if err != nil {
		s.reportRow(row, "stored refresh token does not decrypt")
		return domain.CredentialChange{Action: domain.CredentialDisconnect}, nil
	}
	refresher, app, ok := s.refresher(row.Platform)
	if !ok {
		s.logger.Error("Channel credential cannot be refreshed: platform is not configured", "channel_id", row.ChannelID, "platform", row.Platform)
		return keep, ErrPlatformNotConfigured
	}
	if recent {
		return keep, ErrCredentialUnavailable
	}
	if !s.begin(ctx) {
		return keep, ErrCredentialUnavailable
	}
	*called = true

	// From here on the platform may have replaced the refresh token, so the caller going away must not stop us.
	callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.limits.Refresh)
	defer cancel()
	grant, err := refresher.Refresh(callCtx, app, refreshToken)
	change, outcome := domain.CredentialChange{}, ""
	switch {
	case errors.Is(err, domain.ErrRefreshRejected):
		change, outcome = domain.CredentialChange{Action: domain.CredentialDisconnect}, "rejected by the platform"
	case err != nil || grant == nil || grant.AccessToken == "":
		err, outcome = ErrCredentialUnavailable, "platform gave no usable answer"
	default:
		if change, err = s.replacement(row, grant); err != nil {
			err, outcome = ErrCredentialUnavailable, "new credential could not be encrypted"
		}
	}
	s.record(row.ChannelID, attempt{at: s.now(), refreshed: change.Action == domain.CredentialReplace})
	if outcome != "" {
		s.reportRow(row, outcome)
	}
	if change.Action == domain.CredentialKeep {
		return keep, err
	}
	return change, nil
}

func (s *Service) replacement(row domain.ChannelCredential, grant *domain.TokenGrant) (domain.CredentialChange, error) {
	next := row
	var err error
	if next.EncryptedAccessToken, err = s.cipher.Encrypt(grant.AccessToken); err != nil {
		return domain.CredentialChange{}, err
	}
	next.AccessExpiresAt = optionalTime(grant.ExpiresAt)
	if grant.RefreshToken != "" {
		if next.EncryptedRefreshToken, err = s.SealRefreshToken(row.OrganizationID, row.Platform, row.ExternalID, grant.RefreshToken); err != nil {
			return domain.CredentialChange{}, err
		}
		next.RefreshExpiresAt = optionalTime(grant.RefreshExpiresAt) // never the old token's expiry
	} else if !grant.RefreshExpiresAt.IsZero() {
		next.RefreshExpiresAt = optionalTime(grant.RefreshExpiresAt)
	}
	return domain.CredentialChange{Action: domain.CredentialReplace, Credential: next}, nil
}

func optionalTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func (s *Service) refresher(platform domain.PlatformType) (domain.TokenRefresher, domain.OAuthApp, bool) {
	publisher, err := s.registry.Get(platform)
	if err != nil {
		return nil, domain.OAuthApp{}, false
	}
	refresher, ok := publisher.(domain.TokenRefresher)
	if !ok {
		return nil, domain.OAuthApp{}, false
	}
	app, ok := s.apps(platform)
	return refresher, app, ok && app.ClientID != ""
}

// begin reserves a provider call unless the caller has gone or the process is shutting down.
func (s *Service) begin(ctx context.Context) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing || ctx.Err() != nil {
		return false
	}
	s.running++
	return true
}

func (s *Service) finish() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.running--
	if s.running == 0 && s.idle != nil {
		close(s.idle)
		s.idle = nil
	}
}

func (s *Service) lastAttempt(channelID string, now time.Time) (attempt, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.attempts[channelID]
	return a, ok && now.Sub(a.at) < s.limits.Interval
}

func (s *Service) record(channelID string, a attempt) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, old := range s.attempts {
		if a.at.Sub(old.at) >= s.limits.Interval {
			delete(s.attempts, id)
		}
	}
	s.attempts[channelID] = a
}

func (s *Service) report(channel *domain.Channel, outcome string) {
	s.logger.Warn("Channel credential not refreshed", "channel_id", channel.ID, "platform", channel.Platform, "outcome", outcome)
}

func (s *Service) reportRow(row domain.ChannelCredential, outcome string) {
	s.logger.Warn("Channel credential not refreshed", "channel_id", row.ChannelID, "platform", row.Platform, "outcome", outcome)
}

func (s *Service) notRevoked(removed domain.ChannelCredential, outcome string) {
	s.logger.Warn("Access of a removed channel not revoked", "channel_id", removed.ChannelID, "platform", removed.Platform, "outcome", outcome)
}
