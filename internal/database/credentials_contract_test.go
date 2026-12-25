package database_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/app/credentials"
	"github.com/TruongHoang2004/PostPilot/internal/crypto"
	"github.com/TruongHoang2004/PostPilot/internal/database"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// These tests run the credential service on both stores. The PostgreSQL half needs POSTPILOT_TEST_DATABASE_URL, an
// explicitly designated disposable database.

const rotating = domain.PlatformType("ROTATING") // a platform whose access tokens expire, unlike Facebook

var testNow = time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)

// rotatingPlatform hands out access-N / refresh-N. It refuses a refresh token it has replaced, and two refreshes at once.
type rotatingPlatform struct {
	mu           sync.Mutex
	sent         []string // refresh tokens received
	replaced     map[string]bool
	running      int
	overlap      bool
	allowOverlap bool
	during       func(n int, ctx context.Context) // runs inside the n-th Refresh, before it answers
	answer       func(n int) (*domain.TokenGrant, error)
}

func (*rotatingPlatform) Platform() domain.PlatformType { return rotating }
func (*rotatingPlatform) Describe() domain.PlatformDescriptor {
	return domain.PlatformDescriptor{Platform: rotating, DisplayName: "Rotating", AccountNoun: "Account", MediaTypes: []string{domain.MediaTypeVideo}}
}
func (*rotatingPlatform) Publish(context.Context, domain.PublishRequest) (*domain.PublishResult, error) {
	return nil, errors.New("not used")
}
func (*rotatingPlatform) VerifyToken(context.Context, string) (*domain.TokenHealthResult, error) {
	return nil, errors.New("not used")
}

func (p *rotatingPlatform) Refresh(ctx context.Context, app domain.OAuthApp, refreshToken string) (*domain.TokenGrant, error) {
	p.mu.Lock()
	p.sent = append(p.sent, refreshToken)
	n := len(p.sent)
	p.running++
	p.overlap = p.overlap || p.running > 1
	dead := p.replaced[refreshToken]
	if p.replaced == nil {
		p.replaced = map[string]bool{}
	}
	p.replaced[refreshToken] = true
	p.mu.Unlock()
	defer func() { p.mu.Lock(); p.running--; p.mu.Unlock() }()
	if app.ClientID != "client" {
		return nil, errors.New("wrong application")
	}
	if p.during != nil {
		p.during(n, ctx)
	}
	if p.answer != nil {
		return p.answer(n)
	}
	if dead {
		return nil, domain.ErrRefreshRejected
	}
	return &domain.TokenGrant{AccessToken: fmt.Sprintf("access-%d", n), ExpiresAt: testNow.Add(2 * time.Hour),
		RefreshToken: fmt.Sprintf("refresh-%d", n), RefreshExpiresAt: testNow.Add(180 * 24 * time.Hour)}, nil
}

func (p *rotatingPlatform) calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.sent)
}

// credEnv is one workspace in one store.
type credEnv struct {
	t        *testing.T
	postgres *sql.DB // nil for the in-memory store
	open     func() database.Store
	store    database.Store
	ctx      context.Context
	org      string
	cipher   *crypto.TokenCipher
	platform *rotatingPlatform
	others   []domain.PublisherPort // platforms besides it
	logs     *lockedBuffer
	now      time.Time
	limits   credentials.Limits
	seal     *credentials.Service
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func openPostgres(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("postgres", os.Getenv("POSTPILOT_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func onBothStores(t *testing.T, test func(t *testing.T, e *credEnv)) {
	t.Helper()
	t.Run("memory", func(t *testing.T) {
		store := database.NewInMemoryStore()
		test(t, newCredEnv(t, nil, func() database.Store { return store }))
	})
	t.Run("postgres", func(t *testing.T) { onPostgres(t, test) })
}

func onPostgres(t *testing.T, test func(t *testing.T, e *credEnv)) {
	t.Helper()
	if os.Getenv("POSTPILOT_TEST_DATABASE_URL") == "" {
		t.Skip("disposable PostgreSQL not configured; set POSTPILOT_TEST_DATABASE_URL")
	}
	db := openPostgres(t)
	if _, err := database.NewMigrator(db, slog.New(slog.NewTextHandler(io.Discard, nil))).Up(t.Context()); err != nil {
		t.Fatal(err)
	}
	test(t, newCredEnv(t, db, func() database.Store { return database.NewPostgresStore(openPostgres(t)) }))
}

func newCredEnv(t *testing.T, db *sql.DB, open func() database.Store) *credEnv {
	t.Helper()
	cipher, err := crypto.NewTokenCipher("credential-contract-test-key")
	if err != nil {
		t.Fatal(err)
	}
	e := &credEnv{t: t, postgres: db, open: open, store: open(), cipher: cipher, platform: &rotatingPlatform{}, logs: &lockedBuffer{}, now: testNow,
		limits: credentials.Limits{Refresh: 5 * time.Second, Lock: 5 * time.Second, Slot: 5 * time.Second, Slots: 4, Interval: 30 * time.Second}}
	e.ctx, e.org = e.workspace()
	e.seal = e.service(e.store)
	return e
}

// workspace registers another organization.
func (e *credEnv) workspace() (context.Context, string) {
	e.t.Helper()
	user, org, err := e.store.RegisterAccount(e.t.Context(), &domain.User{Email: unique("user") + "@cred.test", FullName: "Owner", PasswordHash: "h", IsActive: true}, unique("ws"))
	if err != nil {
		e.t.Fatal(err)
	}
	if e.postgres != nil {
		e.t.Cleanup(func() {
			_, _ = e.postgres.ExecContext(context.Background(), "DELETE FROM users WHERE id=$1", user.ID)
			_, _ = e.postgres.ExecContext(context.Background(), "DELETE FROM organizations WHERE id=$1", org.ID)
		})
	}
	return domain.WithTenantContext(e.t.Context(), &domain.TenantContext{OrganizationID: org.ID, UserID: user.ID, OrgRole: domain.OrgRoleOwner}), org.ID
}

var uniqueMu sync.Mutex
var uniqueN int

func unique(prefix string) string {
	uniqueMu.Lock()
	defer uniqueMu.Unlock()
	uniqueN++
	return fmt.Sprintf("%s-%d-%d", prefix, time.Now().UnixNano(), uniqueN)
}

func clientApp(domain.PlatformType) (domain.OAuthApp, bool) {
	return domain.OAuthApp{ClientID: "client", ClientSecret: "secret"}, true
}

func (e *credEnv) logger() *slog.Logger { return slog.New(slog.NewTextHandler(e.logs, nil)) }

func (e *credEnv) service(store database.Store) *credentials.Service {
	e.t.Helper()
	registry, err := domain.NewPublisherRegistry(append([]domain.PublisherPort{e.platform}, e.others...)...)
	if err != nil {
		e.t.Fatal(err)
	}
	return credentials.New(store, e.cipher, registry, clientApp, e.logger()).
		WithClock(func() time.Time { return e.now }).WithLimits(e.limits)
}

type cred struct {
	access, refresh string
	expires, dies   *time.Time
	status          string
}

func at(d time.Duration) *time.Time { t := testNow.Add(d); return &t }

// connect stores a credential the way the connect flow does, on a new account unless id is given.
func (e *credEnv) connect(id string, c cred) *domain.Channel {
	e.t.Helper()
	if id == "" {
		id = unique("account")
	}
	encrypted, err := e.cipher.Encrypt(c.access)
	if err != nil {
		e.t.Fatal(err)
	}
	refresh := ""
	if c.refresh != "" {
		if refresh, err = e.seal.SealRefreshToken(e.org, rotating, id, c.refresh); err != nil {
			e.t.Fatal(err)
		}
	}
	if c.status == "" {
		c.status = domain.TokenStatusActive
	}
	ch, err := e.store.UpsertChannel(e.ctx, &domain.Channel{Platform: rotating, ExternalID: id, Name: "Account", IsActive: true, TokenStatus: c.status,
		EncryptedAccessToken: encrypted, TokenExpiresAt: c.expires, EncryptedRefreshToken: refresh, RefreshTokenExpiresAt: c.dies})
	if err != nil {
		e.t.Fatal(err)
	}
	return e.load(ch.ID)
}

func (e *credEnv) load(id string) *domain.Channel {
	e.t.Helper()
	ch, err := e.store.GetChannelByID(e.ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return ch
}

// stored describes what a channel holds, decrypted: "STATUS access expiry refresh refresh-expiry".
func (e *credEnv) stored(id string) string {
	e.t.Helper()
	ch := e.load(id)
	access, err := e.cipher.Decrypt(ch.EncryptedAccessToken)
	if err != nil {
		access = "?"
	}
	refresh := "-"
	if ch.EncryptedRefreshToken != "" {
		if refresh, err = e.cipher.DecryptBound(ch.EncryptedRefreshToken, crypto.Binding("refresh_token", e.org, string(rotating), ch.ExternalID)); err != nil {
			refresh = "?"
		}
	}
	return fmt.Sprintf("%s %s %s %s %s", ch.TokenStatus, access, ago(ch.TokenExpiresAt), refresh, ago(ch.RefreshTokenExpiresAt))
}

func ago(t *time.Time) string {
	if t == nil {
		return "never"
	}
	return t.Sub(testNow).String()
}

func (e *credEnv) wantStored(id, want string) {
	e.t.Helper()
	if got := e.stored(id); got != want {
		e.t.Fatalf("stored credential\n got %s\nwant %s", got, want)
	}
}

func (e *credEnv) wantCalls(want int) {
	e.t.Helper()
	if got := e.platform.calls(); got != want {
		e.t.Fatalf("got %d provider calls, want %d", got, want)
	}
	if e.platform.overlap && !e.platform.allowOverlap {
		e.t.Fatal("two refreshes of one channel overlapped")
	}
}

func wantToken(t *testing.T, got string, err error, want string, wantErr error) {
	t.Helper()
	if got != want || !errors.Is(err, wantErr) {
		t.Fatalf("got token %q, error %v; want %q, %v", got, err, want, wantErr)
	}
}

const (
	due        = time.Minute // inside the refresh margin
	afterFirst = "ACTIVE access-1 2h0m0s refresh-1 4320h0m0s"
)

func TestCredentialRefreshedBeforeUse(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		for _, tc := range []struct {
			name  string
			cred  cred
			token string
			err   error
			calls int
		}{
			{"valid beyond the margin", cred{access: "old", refresh: "r", expires: at(5*time.Minute + time.Second)}, "old", nil, 0},
			{"at the margin", cred{access: "old", refresh: "r", expires: at(5 * time.Minute)}, "access-1", nil, 1},
			{"inside the margin", cred{access: "old", refresh: "r", expires: at(5*time.Minute - time.Second)}, "access-1", nil, 1},
			{"expired", cred{access: "old", refresh: "r", expires: at(-time.Hour)}, "access-1", nil, 1},
			{"unknown expiry", cred{access: "old", refresh: "r"}, "access-1", nil, 1},
			{"no refresh token", cred{access: "old"}, "old", nil, 0},
			{"no refresh token, expired", cred{access: "old", expires: at(-time.Hour)}, "old", nil, 0},
			{"refresh token expired", cred{access: "old", refresh: "r", expires: at(due), dies: at(-time.Second)}, "", credentials.ErrChannelDisconnected, 0},
			{"refresh token expires now", cred{access: "old", refresh: "r", expires: at(due), dies: at(0)}, "", credentials.ErrChannelDisconnected, 0},
			{"refresh token expires next", cred{access: "old", refresh: "r", expires: at(due), dies: at(time.Second)}, "access-1", nil, 1},
			{"already disconnected", cred{access: "old", refresh: "r", expires: at(time.Hour), status: domain.TokenStatusExpired}, "", credentials.ErrChannelDisconnected, 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				e.t, *e.platform = t, rotatingPlatform{}
				ch := e.connect("", tc.cred)
				token, err := e.service(e.store).AccessToken(e.ctx, ch)
				wantToken(t, token, err, tc.token, tc.err)
				e.wantCalls(tc.calls)
				if after := e.load(ch.ID); after.TokenStatus != ch.TokenStatus || after.EncryptedAccessToken != ch.EncryptedAccessToken || after.EncryptedRefreshToken != ch.EncryptedRefreshToken {
					t.Fatal("the caller's channel must hold the credential that is stored")
				}
				if tc.calls == 1 {
					e.wantStored(ch.ID, afterFirst)
				}
				if errors.Is(tc.err, credentials.ErrChannelDisconnected) && e.load(ch.ID).TokenStatus != domain.TokenStatusExpired {
					t.Fatal("a channel without a working refresh token must be EXPIRED")
				}
			})
		}
		t.Run("access token does not decrypt", func(t *testing.T) {
			e.t, *e.platform = t, rotatingPlatform{}
			ch := e.connect("", cred{access: "old", refresh: "r", expires: at(time.Hour)})
			ch.EncryptedAccessToken = "bm90IGEgY2lwaGVydGV4dCBmb3IgdGhpcyBrZXkgYXQgYWxs"
			if _, err := e.store.UpsertChannel(e.ctx, ch); err != nil {
				t.Fatal(err)
			}
			token, err := e.service(e.store).AccessToken(e.ctx, e.load(ch.ID))
			wantToken(t, token, err, "access-1", nil)
			e.wantCalls(1)
		})
	})
}

func TestCredentialRotation(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		start := cred{access: "old", refresh: "r", expires: at(due), dies: at(48 * time.Hour)}
		for _, tc := range []struct {
			name  string
			grant domain.TokenGrant
			want  string
			err   error
		}{
			{"rotated", domain.TokenGrant{AccessToken: "a", ExpiresAt: *at(time.Hour), RefreshToken: "r2", RefreshExpiresAt: *at(72 * time.Hour)}, "ACTIVE a 1h0m0s r2 72h0m0s", nil},
			{"rotated without expiry", domain.TokenGrant{AccessToken: "a", ExpiresAt: *at(time.Hour), RefreshToken: "r2"}, "ACTIVE a 1h0m0s r2 never", nil},
			{"not rotated", domain.TokenGrant{AccessToken: "a", ExpiresAt: *at(time.Hour)}, "ACTIVE a 1h0m0s r 48h0m0s", nil},
			{"not rotated, new expiry", domain.TokenGrant{AccessToken: "a", ExpiresAt: *at(time.Hour), RefreshExpiresAt: *at(72 * time.Hour)}, "ACTIVE a 1h0m0s r 72h0m0s", nil},
			{"unknown access expiry", domain.TokenGrant{AccessToken: "a"}, "ACTIVE a never r 48h0m0s", nil},
			{"stored to the microsecond", domain.TokenGrant{AccessToken: "a", ExpiresAt: testNow.Add(time.Hour + 1500*time.Nanosecond)}, "ACTIVE a 1h0m0.000001s r 48h0m0s", nil},
			{"no access token", domain.TokenGrant{RefreshToken: "r2"}, "ACTIVE old 1m0s r 48h0m0s", credentials.ErrCredentialUnavailable},
		} {
			t.Run(tc.name, func(t *testing.T) {
				e.t = t
				*e.platform = rotatingPlatform{answer: func(int) (*domain.TokenGrant, error) { g := tc.grant; return &g, nil }}
				ch := e.connect("", start)
				_, err := e.service(e.store).AccessToken(e.ctx, ch)
				if !errors.Is(err, tc.err) {
					t.Fatalf("got %v", err)
				}
				e.wantStored(ch.ID, tc.want)
			})
		}
		t.Run("the next refresh sends the rotated token", func(t *testing.T) {
			e.t, *e.platform = t, rotatingPlatform{}
			ch, svc := e.connect("", start), e.service(e.store)
			if _, err := svc.AccessToken(e.ctx, ch); err != nil {
				t.Fatal(err)
			}
			defer func() { e.now = testNow }()
			e.now = testNow.Add(2 * time.Hour)
			if _, err := svc.AccessToken(e.ctx, e.load(ch.ID)); err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(e.platform.sent, " "); got != "r refresh-1" {
				t.Fatalf("sent %q", got)
			}
		})
	})
}

func TestCredentialRefreshedOnceAcrossProcesses(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		ch := e.connect("", cred{access: "old", refresh: "r", expires: at(due)})
		e.platform.during = func(int, context.Context) { time.Sleep(150 * time.Millisecond) }
		services := []*credentials.Service{e.service(e.open()), e.service(e.open())}
		type result struct {
			token string
			err   error
		}
		results := make(chan result, 8)
		for i := range cap(results) {
			mine := *ch
			go func() {
				token, err := services[i%2].AccessToken(e.ctx, &mine)
				results <- result{token, err}
			}()
		}
		for range cap(results) {
			r := <-results
			wantToken(t, r.token, r.err, "access-1", nil)
		}
		e.wantCalls(1)
		e.wantStored(ch.ID, afterFirst)
	})
}

func TestCredentialSurvivesACallerThatGoesAway(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		ch := e.connect("", cred{access: "old", refresh: "r", expires: at(due)})
		ctx, cancel := context.WithCancel(e.ctx)
		e.platform.during = func(_ int, callCtx context.Context) {
			cancel()
			if _, ok := callCtx.Deadline(); !ok || callCtx.Err() != nil {
				t.Errorf("the provider call needs its own deadline and must outlive the caller: %v", callCtx.Err())
			}
		}
		token, err := e.service(e.store).AccessToken(ctx, ch)
		wantToken(t, token, err, "", credentials.ErrCredentialUnavailable)
		e.wantStored(ch.ID, afterFirst)

	})
}

// lateStore runs a hook right before the credential function, when the lock is already held.
type lateStore struct {
	database.Store
	before func()
}

func (s lateStore) RefreshChannelCredential(ctx context.Context, id string, lock time.Duration, fn database.CredentialFunc) (domain.ChannelCredential, error) {
	return s.Store.RefreshChannelCredential(ctx, id, lock, func(row domain.ChannelCredential) (domain.CredentialChange, error) {
		s.before()
		return fn(row)
	})
}

func TestCredentialNotRefreshedForACallerThatHasGone(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		ch := e.connect("", cred{access: "old", refresh: "r", expires: at(due)})
		ctx, cancel := context.WithCancel(e.ctx)
		token, err := e.service(lateStore{e.store, cancel}).AccessToken(ctx, ch)
		wantToken(t, token, err, "", credentials.ErrCredentialUnavailable)
		e.wantCalls(0)
		e.wantStored(ch.ID, "ACTIVE old 1m0s r never")
	})
}

// killLockHolder ends the connection whose transaction holds the credential lock.
func (e *credEnv) killLockHolder() {
	e.t.Helper()
	var killed int
	if err := e.postgres.QueryRowContext(context.Background(), `SELECT count(*) FROM (SELECT pg_terminate_backend(pid) FROM pg_locks
		WHERE locktype = 'advisory' AND granted AND database = (SELECT oid FROM pg_database WHERE datname = current_database())) k`).Scan(&killed); err != nil || killed != 1 {
		e.t.Errorf("terminated %d backends, %v", killed, err)
	}
}

func TestPostgresCredentialSurvivesALostConnection(t *testing.T) {
	t.Run("alone", func(t *testing.T) {
		onPostgres(t, func(t *testing.T, e *credEnv) {
			ch := e.connect("", cred{access: "old", refresh: "r", expires: at(due)})
			e.platform.during = func(int, context.Context) { e.killLockHolder() }
			token, err := e.service(e.store).AccessToken(e.ctx, ch)
			wantToken(t, token, err, "access-1", nil)
			e.wantStored(ch.ID, afterFirst)
		})
	})
	t.Run("while another process is refused with the old token", func(t *testing.T) {
		onPostgres(t, func(t *testing.T, e *credEnv) {
			ch := e.connect("", cred{access: "old", refresh: "r", expires: at(due)})
			e.platform.allowOverlap = true
			waiting, waiterDone := make(chan struct{}), make(chan error, 1)
			e.platform.during = func(n int, _ context.Context) {
				if n != 1 {
					return
				}
				mine := *ch
				go func() {
					close(waiting)
					_, err := e.service(e.open()).AccessToken(e.ctx, &mine)
					waiterDone <- err
				}()
				<-waiting
				time.Sleep(100 * time.Millisecond) // it is now waiting for the lock
				e.killLockHolder()
				if err := <-waiterDone; !errors.Is(err, credentials.ErrChannelDisconnected) {
					t.Errorf("the waiter got %v", err)
				}
				if got := e.load(ch.ID).TokenStatus; got != domain.TokenStatusExpired {
					t.Errorf("the waiter should have disconnected the channel, status %s", got)
				}
			}
			token, err := e.service(e.store).AccessToken(e.ctx, ch)
			wantToken(t, token, err, "access-1", nil)
			e.wantStored(ch.ID, afterFirst)
		})
	})
}

// The second write must not hang behind another session that holds the channel row.
func TestPostgresCredentialRewriteWaitIsBounded(t *testing.T) {
	onPostgres(t, func(t *testing.T, e *credEnv) {
		ch := e.connect("", cred{access: "old", refresh: "r", expires: at(due)})
		blocker, err := e.postgres.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer blocker.Rollback()
		if _, err := blocker.ExecContext(t.Context(), "SELECT 1 FROM channels WHERE id=$1 FOR UPDATE", ch.ID); err != nil {
			t.Fatal(err)
		}
		e.limits.Lock = 200 * time.Millisecond
		e.platform.during = func(int, context.Context) { e.killLockHolder() }
		started := time.Now()
		token, err := e.service(e.store).AccessToken(e.ctx, ch)
		wantToken(t, token, err, "", credentials.ErrCredentialUnavailable)
		if took := time.Since(started); took > 3*time.Second {
			t.Fatalf("waited %s", took)
		}
		if !strings.Contains(e.logs.String(), `level=ERROR msg="Refreshed channel credential could not be stored`) {
			t.Fatalf("a lost credential must be logged as an error: %s", e.logs)
		}
	})
}

func TestCredentialServiceCloses(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		ch := e.connect("", cred{access: "old", refresh: "r", expires: at(due)})
		other := e.connect("", cred{access: "old", refresh: "r-other", expires: at(due)})
		svc := e.service(e.store)
		entered, release, closed, done := make(chan struct{}), make(chan struct{}), make(chan error, 1), make(chan struct{})
		e.platform.during = func(int, context.Context) { close(entered); <-release }
		go func() { defer close(done); _, _ = svc.AccessToken(e.ctx, ch) }()
		<-entered

		short, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer cancel()
		if err := svc.Close(short); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Close must give up when its context ends, got %v", err)
		}
		go func() { closed <- svc.Close(context.Background()) }()
		select {
		case err := <-closed:
			t.Fatalf("Close returned %v while a provider call was running", err)
		case <-time.After(50 * time.Millisecond):
		}
		token, err := svc.AccessToken(e.ctx, other)
		wantToken(t, token, err, "", credentials.ErrCredentialUnavailable)

		close(release)
		if err := <-closed; err != nil {
			t.Fatal(err)
		}
		e.wantStored(ch.ID, afterFirst) // stored before Close returned
		<-done
		e.wantCalls(1)
		if err := svc.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
}

func TestCredentialReconnectWins(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		for name, answer := range map[string]func(int) (*domain.TokenGrant, error){
			"refresh succeeds":   nil,
			"refresh is refused": func(int) (*domain.TokenGrant, error) { return nil, domain.ErrRefreshRejected },
		} {
			t.Run(name, func(t *testing.T) {
				e.t = t
				*e.platform = rotatingPlatform{answer: answer}
				ch := e.connect("", cred{access: "old", refresh: "r", expires: at(due)})
				e.platform.during = func(int, context.Context) {
					e.connect(ch.ExternalID, cred{access: "reconnected", refresh: "new", expires: at(time.Hour)})
				}
				token, err := e.service(e.store).AccessToken(e.ctx, ch)
				wantToken(t, token, err, "reconnected", nil)
				e.wantStored(ch.ID, "ACTIVE reconnected 1h0m0s new never")
			})
		}
		t.Run("a stale copy does not disconnect", func(t *testing.T) {
			e.t, *e.platform = t, rotatingPlatform{}
			stale := e.connect("", cred{access: "old", refresh: "r", expires: at(due), dies: at(-time.Hour), status: domain.TokenStatusExpired})
			e.connect(stale.ExternalID, cred{access: "reconnected", refresh: "new", expires: at(time.Hour)})
			token, err := e.service(e.store).AccessToken(e.ctx, stale)
			wantToken(t, token, err, "reconnected", nil)
			e.wantCalls(0)
			e.wantStored(stale.ID, "ACTIVE reconnected 1h0m0s new never")
		})
		t.Run("reconnected without a refresh token", func(t *testing.T) {
			e.t, *e.platform = t, rotatingPlatform{}
			stale := e.connect("", cred{access: "old", refresh: "r", expires: at(due)})
			e.connect(stale.ExternalID, cred{access: "manual"})
			token, err := e.service(e.store).AccessToken(e.ctx, stale)
			wantToken(t, token, err, "manual", nil)
			e.wantCalls(0)
			e.wantStored(stale.ID, "ACTIVE manual never - never")
		})
	})
}

func TestCredentialLockWaitIsBounded(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		ch := e.connect("", cred{access: "old", refresh: "r", expires: at(due)})
		entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
		e.platform.during = func(int, context.Context) { close(entered); <-release }
		holder := e.service(e.store)
		mine := *ch
		go func() { defer close(done); _, _ = holder.AccessToken(e.ctx, &mine) }()
		<-entered

		e.limits.Lock = 200 * time.Millisecond
		waiter := e.service(e.open())
		cancelled, cancel := context.WithTimeout(e.ctx, 50*time.Millisecond)
		defer cancel()
		for name, ctx := range map[string]context.Context{"timed out": e.ctx, "cancelled": cancelled} {
			mine := *ch
			started := time.Now()
			token, err := waiter.AccessToken(ctx, &mine)
			wantToken(t, token, err, "", credentials.ErrCredentialUnavailable)
			if took := time.Since(started); took > 2*time.Second {
				t.Fatalf("%s: waited %s", name, took)
			}
		}
		e.wantStored(ch.ID, "ACTIVE old 1m0s r never")
		close(release)
		<-done
		e.wantCalls(1)
		e.wantStored(ch.ID, afterFirst)
	})
}

// countingStore reports how often the credential lock was entered.
type countingStore struct {
	database.Store
	mu      sync.Mutex
	entered int
}

func (c *countingStore) RefreshChannelCredential(ctx context.Context, id string, lock time.Duration, fn database.CredentialFunc) (domain.ChannelCredential, error) {
	c.mu.Lock()
	c.entered++
	c.mu.Unlock()
	return c.Store.RefreshChannelCredential(ctx, id, lock, fn)
}

func TestCredentialRefreshesAreLimited(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		t.Run("slots", func(t *testing.T) {
			e.t, *e.platform = t, rotatingPlatform{}
			defer func(l credentials.Limits) { e.limits = l }(e.limits)
			e.limits.Slots, e.limits.Slot = 1, 50*time.Millisecond
			first := e.connect("", cred{access: "old", refresh: "r", expires: at(due)})
			second := e.connect("", cred{access: "old", refresh: "r2", expires: at(due)})
			store := &countingStore{Store: e.store}
			registry, _ := domain.NewPublisherRegistry(e.platform)
			svc := credentials.New(store, e.cipher, registry, clientApp, slog.New(slog.NewTextHandler(io.Discard, nil))).WithClock(func() time.Time { return testNow }).WithLimits(e.limits)
			entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			e.platform.during = func(int, context.Context) { close(entered); <-release }
			go func() { defer close(done); _, _ = svc.AccessToken(e.ctx, first) }()
			<-entered
			token, err := svc.AccessToken(e.ctx, second)
			wantToken(t, token, err, "", credentials.ErrCredentialUnavailable)
			if store.entered != 1 {
				t.Fatal("a caller without a slot must not open a transaction")
			}
			close(release)
			<-done
		})
		t.Run("a crowd on one channel", func(t *testing.T) {
			e.t, *e.platform = t, rotatingPlatform{}
			defer func(l credentials.Limits) { e.limits = l }(e.limits)
			e.limits.Slots, e.limits.Slot = 2, 300*time.Millisecond
			busy := e.connect("", cred{access: "old", refresh: "r", expires: at(due)})
			quiet := e.connect("", cred{access: "old", refresh: "r2", expires: at(due)})
			svc := e.service(e.store)
			entered, release := make(chan struct{}), make(chan struct{})
			e.platform.allowOverlap = true // of two channels
			e.platform.during = func(n int, _ context.Context) {
				if n == 1 {
					close(entered)
					<-release
				}
			}
			var crowd sync.WaitGroup
			for range 6 {
				mine := *busy
				crowd.Go(func() { _, _ = svc.AccessToken(e.ctx, &mine) })
			}
			<-entered
			time.Sleep(50 * time.Millisecond) // the others are waiting now
			token, err := svc.AccessToken(e.ctx, quiet)
			close(release)
			crowd.Wait()
			wantToken(t, token, err, "access-2", nil)
			e.wantCalls(2)
		})
		for name, answer := range map[string]func(int) (*domain.TokenGrant, error){
			"after a failure": func(int) (*domain.TokenGrant, error) { return nil, errors.New("down") },
			"after an answer that is due at once": func(int) (*domain.TokenGrant, error) {
				return &domain.TokenGrant{AccessToken: "short", ExpiresAt: *at(due)}, nil
			},
		} {
			t.Run(name, func(t *testing.T) {
				e.t, *e.platform = t, rotatingPlatform{answer: answer}
				defer func() { e.now = testNow }()
				ch, svc := e.connect("", cred{access: "old", refresh: "r", expires: at(due)}), e.service(e.store)
				first, firstErr := svc.AccessToken(e.ctx, e.load(ch.ID))
				e.now = testNow.Add(29 * time.Second)
				again, err := svc.AccessToken(e.ctx, e.load(ch.ID))
				if again != first || !errors.Is(err, firstErr) {
					t.Fatalf("got %q %v, then %q %v", first, firstErr, again, err)
				}
				e.wantCalls(1)
				e.now = testNow.Add(30 * time.Second)
				_, _ = svc.AccessToken(e.ctx, e.load(ch.ID))
				e.wantCalls(2)
			})
		}
		t.Run("a reconnect is used at once", func(t *testing.T) {
			e.t, *e.platform = t, rotatingPlatform{answer: func(int) (*domain.TokenGrant, error) { return nil, errors.New("down") }}
			ch, svc := e.connect("", cred{access: "old", refresh: "r", expires: at(due)}), e.service(e.store)
			if _, err := svc.AccessToken(e.ctx, ch); !errors.Is(err, credentials.ErrCredentialUnavailable) {
				t.Fatal(err)
			}
			e.connect(ch.ExternalID, cred{access: "reconnected", refresh: "new", expires: at(time.Hour)})
			token, err := svc.AccessToken(e.ctx, ch) // still the stale copy
			wantToken(t, token, err, "reconnected", nil)
			e.wantCalls(1)
		})
	})
}

func TestCredentialRenew(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		valid := cred{access: "old", refresh: "r", expires: at(time.Hour)}
		t.Run("refused although not due", func(t *testing.T) {
			e.t, *e.platform = t, rotatingPlatform{}
			ch, svc := e.connect("", valid), e.service(e.store)
			token, err := svc.Renew(e.ctx, ch)
			wantToken(t, token, err, "access-1", nil)
			e.wantStored(ch.ID, afterFirst)
			token, err = svc.Renew(e.ctx, ch) // the new token is refused too
			wantToken(t, token, err, "", credentials.ErrCredentialUnavailable)
			e.wantCalls(1)
		})
		t.Run("already renewed elsewhere", func(t *testing.T) {
			e.t, *e.platform = t, rotatingPlatform{}
			stale := e.connect("", valid)
			e.connect(stale.ExternalID, cred{access: "newer", refresh: "r2", expires: at(time.Hour)})
			token, err := e.service(e.store).Renew(e.ctx, stale)
			wantToken(t, token, err, "newer", nil)
			e.wantCalls(0)
		})
		t.Run("rejected", func(t *testing.T) {
			e.t, *e.platform = t, rotatingPlatform{answer: func(int) (*domain.TokenGrant, error) { return nil, domain.ErrRefreshRejected }}
			ch := e.connect("", valid)
			token, err := e.service(e.store).Renew(e.ctx, ch)
			wantToken(t, token, err, "", credentials.ErrChannelDisconnected)
			e.wantStored(ch.ID, "EXPIRED old 1h0m0s r never")
			if ch.TokenStatus != domain.TokenStatusExpired {
				t.Fatal("the caller's channel must show the disconnect")
			}
		})
		t.Run("without a refresh token", func(t *testing.T) {
			e.t, *e.platform = t, rotatingPlatform{}
			token, err := e.service(e.store).Renew(e.ctx, e.connect("", cred{access: "old"}))
			wantToken(t, token, err, "", credentials.ErrCredentialUnavailable)
			e.wantCalls(0)
		})
	})
}

// A check that found the token valid must not undo a disconnect another process made meanwhile.
func TestCredentialCheckKeepsADisconnect(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		ch := e.connect("", cred{access: "old", refresh: "r", expires: at(time.Hour), status: domain.TokenStatusExpired})
		if err := e.store.MarkChannelTokenChecked(e.ctx, ch.ID, testNow); err != nil {
			t.Fatal(err)
		}
		after := e.load(ch.ID)
		if after.TokenStatus != domain.TokenStatusExpired || after.LastCheckedAt == nil || !after.LastCheckedAt.Equal(testNow) {
			t.Fatalf("got %s checked at %v", after.TokenStatus, after.LastCheckedAt)
		}
		foreign, _ := e.workspace()
		if err := e.store.MarkChannelTokenChecked(foreign, ch.ID, testNow.Add(time.Hour)); err == nil {
			t.Fatal("another workspace must not touch the channel")
		}
		if again := e.load(ch.ID); !again.LastCheckedAt.Equal(testNow) {
			t.Fatal("another workspace changed the channel")
		}
	})
}

func TestCredentialBelongsToItsWorkspace(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		foreign, foreignOrg := e.workspace()
		plain := e.connect("", cred{access: "page"})
		refreshable := e.connect("", cred{access: "old", refresh: "r", expires: at(due)})
		svc := e.service(e.store)
		for name, use := range map[string]func(context.Context, *domain.Channel) (string, error){"AccessToken": svc.AccessToken, "Renew": svc.Renew} {
			for _, ch := range []*domain.Channel{plain, refreshable} {
				for _, ctx := range []context.Context{foreign, t.Context()} {
					if token, err := use(ctx, ch); token != "" || !errors.Is(err, domain.ErrChannelNotFound) {
						t.Fatalf("%s: got %q %v", name, token, err)
					}
				}
			}
		}
		// A copy that claims the other workspace is refused by the store, without waiting for the lock.
		forged := *refreshable
		forged.OrganizationID = foreignOrg
		entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
		e.platform.during = func(int, context.Context) { close(entered); <-release }
		go func() { defer close(done); _, _ = e.service(e.open()).AccessToken(e.ctx, refreshable) }()
		<-entered
		started := time.Now()
		if token, err := svc.AccessToken(foreign, &forged); token != "" || !errors.Is(err, domain.ErrChannelNotFound) {
			t.Fatalf("got %q %v", token, err)
		}
		if took := time.Since(started); took > time.Second {
			t.Fatalf("waited %s for another workspace's lock", took)
		}
		close(release)
		<-done
		e.wantCalls(1)
	})
}

func TestCredentialRefreshTokenIsBoundToItsChannel(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		donor := e.connect("", cred{access: "old", refresh: "r", expires: at(due)})
		unbound, err := e.cipher.Encrypt("r")
		if err != nil {
			t.Fatal(err)
		}
		for name, ciphertext := range map[string]string{"from another channel": donor.EncryptedRefreshToken, "not bound": unbound} {
			t.Run(name, func(t *testing.T) {
				e.t = t
				ch := e.connect("", cred{access: "old", refresh: "own", expires: at(due)})
				ch.EncryptedRefreshToken = ciphertext
				if _, err := e.store.UpsertChannel(e.ctx, ch); err != nil {
					t.Fatal(err)
				}
				token, err := e.service(e.store).AccessToken(e.ctx, e.load(ch.ID))
				wantToken(t, token, err, "", credentials.ErrChannelDisconnected)
				e.wantCalls(0)
				if got := e.load(ch.ID).TokenStatus; got != domain.TokenStatusExpired {
					t.Fatalf("status %s", got)
				}
			})
		}
	})
}

// The connect flow seals the token with the workspace id as the client spelled it.
func TestCredentialWorkspaceIDMayBeUpperCase(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		ch := e.connect("", cred{access: "old", refresh: "unused", expires: at(due)})
		sealed, err := e.seal.SealRefreshToken(strings.ToUpper(e.org), rotating, ch.ExternalID, "r")
		if err != nil {
			t.Fatal(err)
		}
		ch.EncryptedRefreshToken = sealed
		if _, err := e.store.UpsertChannel(e.ctx, ch); err != nil {
			t.Fatal(err)
		}
		token, err := e.service(e.store).AccessToken(e.ctx, e.load(ch.ID))
		wantToken(t, token, err, "access-1", nil)
	})
}

func TestCredentialErrorsHoldNoSecret(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		leak := errors.New("Post https://rotating.example/token?client_secret=secret&refresh_token=r-secret: timeout")
		for name, answer := range map[string]func(int) (*domain.TokenGrant, error){
			"transport": func(int) (*domain.TokenGrant, error) { return nil, leak },
			"rejected":  func(int) (*domain.TokenGrant, error) { return nil, errors.Join(domain.ErrRefreshRejected, leak) },
		} {
			e.platform.answer = answer
			_, err := e.service(e.store).AccessToken(e.ctx, e.connect("", cred{access: "a-secret", refresh: "r-secret", expires: at(due)}))
			if err == nil || strings.Contains(err.Error()+e.logs.String(), "secret") || strings.Contains(e.logs.String(), "https://") {
				t.Fatalf("%s: error %v, logs %s", name, err, e.logs.String())
			}
		}
	})
}
