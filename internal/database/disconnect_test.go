package database_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/app/credentials"
	"github.com/TruongHoang2004/PostPilot/internal/database"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// connectedBy gives a channel a connection of its workspace.
func (e *credEnv) connectedBy(ch *domain.Channel, account string) string {
	e.t.Helper()
	conn, err := e.store.UpsertConnection(e.ctx, &domain.ChannelConnection{Platform: rotating, AccountID: account, AccountName: "Account"})
	if err != nil {
		e.t.Fatal(err)
	}
	ch.ConnectionID = conn.ID
	if _, err := e.store.UpsertChannel(e.ctx, ch); err != nil {
		e.t.Fatal(err)
	}
	return conn.ID
}

func (e *credEnv) connections() (accounts []string) {
	e.t.Helper()
	all, err := e.store.ListConnections(e.ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, c := range all {
		accounts = append(accounts, fmt.Sprintf("%s %d", c.AccountID, c.PageCount))
	}
	return accounts
}

func (e *credEnv) postOn(ch *domain.Channel) *domain.Post {
	e.t.Helper()
	post, err := e.store.CreatePost(e.ctx, &domain.Post{ChannelID: ch.ID, Content: "hello", MediaType: domain.MediaTypeNone, Status: domain.PostStatusScheduled, ScheduledAt: time.Now().Add(-time.Minute), MaxRetries: 3})
	if err != nil {
		e.t.Fatal(err)
	}
	return post
}

// start brings a post into the run of a worker.
func (e *credEnv) start(post *domain.Post) (run string) {
	e.t.Helper()
	queued, err := e.store.QueuePost(e.ctx, post.ID, post.PublishRun, time.Now())
	if err != nil {
		e.t.Fatal(err)
	}
	run = domain.NewRunID()
	if _, err := e.store.StartPost(e.ctx, post.ID, queued.PublishRun, run); err != nil {
		e.t.Fatal(err)
	}
	return run
}

func TestRemoveChannel(t *testing.T) {
	const wait = 5 * time.Second
	onBothStores(t, func(t *testing.T, e *credEnv) {
		first, second := e.connect("", cred{access: "a1", refresh: "r1", expires: at(time.Hour)}), e.connect("", cred{access: "a2", refresh: "r2"})
		e.connectedBy(first, "both")
		e.connectedBy(second, "both")
		post := e.postOn(first)

		foreign, _ := e.workspace()
		if _, _, err := e.store.RemoveChannel(foreign, first.ID, true, wait); !errors.Is(err, domain.ErrChannelNotFound) {
			t.Fatalf("another workspace: %v", err)
		}
		// A post on its way keeps the channel, one that failed or waits for its time does not, and neither does one of another
		// channel.
		theirs := e.postOn(second)
		theirRun := e.start(theirs)
		run := e.start(post)
		if _, open, err := e.store.RemoveChannel(e.ctx, first.ID, false, wait); !errors.Is(err, domain.ErrChannelBusy) || open != 1 {
			t.Fatalf("with a post in a run: %d, %v", open, err)
		}
		if err := errors.Join(e.store.SavePublishHandle(e.ctx, post.ID, run, "sealed"), e.store.MarkPostAwaiting(e.ctx, post.ID, run, time.Minute)); err != nil {
			t.Fatal(err)
		}
		if _, open, err := e.store.RemoveChannel(e.ctx, first.ID, false, wait); !errors.Is(err, domain.ErrChannelBusy) || open != 1 {
			t.Fatalf("with a waiting post: %d, %v", open, err)
		}
		if got := e.load(first.ID); got.EncryptedRefreshToken != first.EncryptedRefreshToken || !reflect.DeepEqual(e.connections(), []string{"both 2"}) {
			t.Fatalf("the refusal has changed something: %+v %v", got, e.connections())
		}
		removed, open, err := e.store.RemoveChannel(e.ctx, first.ID, true, wait)
		if err != nil || open != 1 || removed.EncryptedRefreshToken != first.EncryptedRefreshToken || removed.EncryptedAccessToken != first.EncryptedAccessToken ||
			removed.ExternalID != first.ExternalID || removed.OrganizationID != e.org || removed.AccessExpiresAt == nil || !removed.AccessExpiresAt.Equal(testNow.Add(time.Hour)) {
			t.Fatalf("%+v, %d, %v", removed, open, err)
		}
		if _, err := e.store.GetChannelByID(e.ctx, first.ID); err == nil {
			t.Fatal("the channel is still there")
		}
		if _, err := e.store.GetPostByID(e.ctx, post.ID); !errors.Is(err, domain.ErrPostNotFound) {
			t.Fatalf("its post: %v", err)
		}
		if got := e.connections(); !reflect.DeepEqual(got, []string{"both 1"}) {
			t.Fatalf("connection of the other channel: %v", got)
		}
		if err := e.store.MarkPostFailedOrRetry(e.ctx, theirs.ID, theirRun, domain.RunFailure{RetryCount: 1, Message: "no"}); err != nil {
			t.Fatalf("the post of the other channel: %v", err)
		}
		failed := e.postOn(second)
		if err := e.store.MarkPostFailedOrRetry(e.ctx, failed.ID, e.start(failed), domain.RunFailure{RetryCount: 1, Message: "no"}); err != nil {
			t.Fatal(err)
		}
		e.postOn(second)
		if _, open, err := e.store.RemoveChannel(e.ctx, second.ID, false, wait); err != nil || open != 0 {
			t.Fatalf("%d, %v", open, err)
		}
		if got := e.connections(); len(got) != 0 {
			t.Fatalf("a connection nothing uses: %v", got)
		}
		if _, _, err := e.store.RemoveChannel(e.ctx, second.ID, true, wait); !errors.Is(err, domain.ErrChannelNotFound) {
			t.Fatalf("once more: %v", err)
		}
	})
}

// The platform may replace the refresh token while a channel is being removed: the new one has to be revoked.
func TestRemoveChannelWaitsForARefresh(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		ch := e.connect("", cred{access: "old", refresh: "r", expires: at(due)})
		entered, release := make(chan struct{}), make(chan struct{})
		e.platform.during = func(int, context.Context) { close(entered); <-release }
		refreshed := make(chan error, 1)
		go func() { _, err := e.service(e.open()).AccessToken(e.ctx, e.load(ch.ID)); refreshed <- err }()
		<-entered
		if _, _, err := e.store.RemoveChannel(e.ctx, ch.ID, false, 50*time.Millisecond); err == nil || errors.Is(err, domain.ErrChannelNotFound) {
			t.Fatalf("while the refresh runs: %v", err)
		}
		type answer struct {
			removed domain.ChannelCredential
			err     error
		}
		answers := make(chan answer, 1)
		go func() {
			removed, _, err := e.store.RemoveChannel(e.ctx, ch.ID, false, 5*time.Second)
			answers <- answer{removed, err}
		}()
		time.Sleep(50 * time.Millisecond)
		close(release)
		got := <-answers
		if err := <-refreshed; err != nil || got.err != nil {
			t.Fatal(err, got.err)
		}
		if got.removed.EncryptedRefreshToken == ch.EncryptedRefreshToken {
			t.Fatal("the credential from before the refresh")
		}
	})
}

// A post is started or its channel is removed, never both.
func TestRemoveChannelAgainstAStart(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		other := e.open()
		started, gone := 0, 0
		for n := range 60 {
			ch := e.connect("", cred{access: "a", refresh: "r"})
			post := e.postOn(ch)
			queued, err := e.store.QueuePost(e.ctx, post.ID, post.PublishRun, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			var wait sync.WaitGroup
			var startErr, removeErr error
			wait.Add(2)
			go func() {
				defer wait.Done()
				time.Sleep(time.Duration(n%3) * time.Millisecond)
				_, startErr = other.StartPost(e.ctx, post.ID, queued.PublishRun, domain.NewRunID())
			}()
			go func() {
				defer wait.Done()
				time.Sleep(time.Duration(n%2) * time.Millisecond)
				_, _, removeErr = e.store.RemoveChannel(e.ctx, ch.ID, false, 5*time.Second)
			}()
			wait.Wait()
			switch {
			case startErr == nil && errors.Is(removeErr, domain.ErrChannelBusy):
				started++
			case removeErr == nil && errors.Is(startErr, domain.ErrPostNotFound):
				gone++
			default:
				t.Fatalf("start: %v, removal: %v", startErr, removeErr)
			}
		}
		t.Logf("started %d, removed %d", started, gone)
	})
}

// A channel that is being connected with the same account at that moment keeps its connection.
func TestPostgresRemoveChannelWhileAnotherIsConnected(t *testing.T) {
	onPostgres(t, func(t *testing.T, e *credEnv) {
		first := e.connect("", cred{access: "a", refresh: "r"})
		connection := e.connectedBy(first, "shared")
		second := e.connect("", cred{access: "b", refresh: "r"})
		tx, err := e.postgres.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(t.Context(), "UPDATE channels SET connection_id = $1 WHERE id = $2", connection, second.ID); err != nil {
			t.Fatal(err)
		}
		removed := make(chan error, 1)
		go func() {
			_, _, err := e.store.RemoveChannel(e.ctx, first.ID, false, 5*time.Second)
			removed <- err
		}()
		time.Sleep(300 * time.Millisecond)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := <-removed; err != nil {
			t.Fatal(err)
		}
		if got := e.connections(); !reflect.DeepEqual(got, []string{"shared 1"}) {
			t.Fatalf("connections %v", got)
		}
	})
}

// A post that is being stored at that moment is not lost without a word when a run has it already.
func TestPostgresRemoveChannelWhileAPostIsStored(t *testing.T) {
	onPostgres(t, func(t *testing.T, e *credEnv) {
		ch := e.connect("", cred{access: "a", refresh: "r"})
		tx, err := e.postgres.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(t.Context(), `INSERT INTO posts (organization_id, channel_id, content, status, scheduled_at) VALUES ($1, $2, 'new', 'PROCESSING', NOW())`, e.org, ch.ID); err != nil {
			t.Fatal(err)
		}
		removed := make(chan error, 1)
		go func() {
			_, _, err := e.store.RemoveChannel(e.ctx, ch.ID, false, 5*time.Second)
			removed <- err
		}()
		time.Sleep(300 * time.Millisecond)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := <-removed; !errors.Is(err, domain.ErrChannelBusy) {
			t.Fatalf("got %v", err)
		}
	})
}

// A library item is locked before its posts everywhere, so somebody who restores it does not end up in a deadlock with the
// removal of its channel.
func TestPostgresRemoveChannelWhileALibraryItemChanges(t *testing.T) {
	onPostgres(t, func(t *testing.T, e *credEnv) {
		ch := e.connect("", cred{access: "a", refresh: "r"})
		item, err := e.store.CreateLibraryItem(e.ctx, &domain.LibraryItem{Title: "Item", ChannelID: ch.ID, Content: "hello", MediaType: domain.MediaTypeNone})
		if err != nil {
			t.Fatal(err)
		}
		post := e.postOn(ch)
		e.exec("UPDATE posts SET library_item_id = $1 WHERE id = $2", item.ID, post.ID)
		tx, err := e.postgres.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(t.Context(), "UPDATE library_items SET updated_at = NOW() WHERE id = $1", item.ID); err != nil {
			t.Fatal(err)
		}
		removed := make(chan error, 1)
		go func() {
			_, _, err := e.store.RemoveChannel(e.ctx, ch.ID, false, 5*time.Second)
			removed <- err
		}()
		time.Sleep(300 * time.Millisecond)
		if _, err := tx.ExecContext(t.Context(), "UPDATE posts SET updated_at = NOW() WHERE library_item_id = $1", item.ID); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := <-removed; err != nil {
			t.Fatal(err)
		}
		if kept, err := e.store.GetLibraryItem(e.ctx, item.ID); err != nil || kept.ChannelID != "" {
			t.Fatalf("%+v, %v", kept, err)
		}
	})
}

// Told of an error, nobody would take back the access to a channel that is gone.
func TestPostgresRemoveChannelWithoutAnAnswerToItsCommit(t *testing.T) {
	onPostgres(t, func(t *testing.T, e *credEnv) {
		for _, committed := range []bool{true, false} {
			ch := e.connect("", cred{access: "a", refresh: "r", expires: at(time.Hour)})
			ctx, leave := context.WithCancel(e.ctx) // the usual reason: the client has gone just then
			db := sql.OpenDB(lossy{committed: committed, then: leave})
			t.Cleanup(func() { db.Close() })
			removed, _, err := database.NewPostgresStore(db).RemoveChannel(ctx, ch.ID, false, time.Second)
			if (err == nil) != committed {
				t.Fatalf("committed %v: %v", committed, err)
			}
			if left, err := e.store.ListChannels(e.ctx); err != nil || (len(left) == 0) != committed {
				t.Fatalf("committed %v: %d channels left, %v", committed, len(left), err)
			}
			if committed && (removed.ChannelID != ch.ID || removed.EncryptedRefreshToken != ch.EncryptedRefreshToken) {
				t.Fatalf("%+v", removed)
			}
		}
	})
}

func TestRenameChannel(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		ch := e.connect("", cred{access: "a", refresh: "r"})
		if err := e.store.RenameChannel(e.ctx, ch.ID, "Tên mới"); err != nil {
			t.Fatal(err)
		}
		foreign, _ := e.workspace()
		if err := e.store.RenameChannel(foreign, ch.ID, "Foreign"); err == nil {
			t.Fatal("another workspace must not touch the channel")
		}
		if got := e.load(ch.ID); got.Name != "Tên mới" || got.EncryptedRefreshToken != ch.EncryptedRefreshToken {
			t.Fatalf("%+v", got)
		}
	})
}

// A connection that is the account itself is called what the account is called. The person behind another one is not.
func TestRenameChannelRenamesItsConnection(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		own, shared := e.connect("", cred{access: "a", refresh: "r"}), e.connect("", cred{access: "b", refresh: "s"})
		untouched := e.connect("", cred{access: "c", refresh: "t"})
		e.connectedBy(own, own.ExternalID)
		e.connectedBy(shared, "person")
		e.connectedBy(untouched, untouched.ExternalID)
		foreign, _ := e.workspace()
		if err := e.store.RenameChannel(foreign, own.ID, "Foreign"); err == nil {
			t.Fatal("another workspace must not touch the channel")
		}
		names := func() string {
			t.Helper()
			all, err := e.store.ListConnections(e.ctx)
			if err != nil {
				t.Fatal(err)
			}
			name := map[string]string{}
			for _, c := range all {
				name[c.AccountID] = c.AccountName
			}
			return name[own.ExternalID] + ", " + name["person"] + ", " + name[untouched.ExternalID]
		}
		if got := names(); got != "Account, Account, Account" {
			t.Fatalf("before: %s", got)
		}
		for _, ch := range []*domain.Channel{own, shared} {
			if err := e.store.RenameChannel(e.ctx, ch.ID, "Tên mới"); err != nil {
				t.Fatal(err)
			}
		}
		if got := names(); got != "Tên mới, Account, Account" {
			t.Fatalf("after: %s", got)
		}
	})
}

// leavable is a platform where access can be taken back and an account can change behind its token.
type leavable struct {
	*rotatingPlatform
	account string
	revoked []domain.TokenGrant
	during  func(context.Context) // of a revocation
	err     error
}

func (p *leavable) VerifyToken(context.Context, string) (*domain.TokenHealthResult, error) {
	return &domain.TokenHealthResult{IsValid: true, AccountID: p.account, AccountName: "Now"}, nil
}

func (p *leavable) Revoke(ctx context.Context, app domain.OAuthApp, held domain.TokenGrant) error {
	if app.ClientID != "client" {
		return errors.New("wrong application")
	}
	if p.during != nil {
		p.during(ctx)
	}
	p.revoked = append(p.revoked, held)
	return p.err
}

func TestAccountBehindATokenHasChanged(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		ch, p := e.connect("", cred{access: "a", refresh: "r", expires: at(time.Hour)}), &leavable{rotatingPlatform: e.platform}
		svc := e.service(e.store)
		for account, want := range map[string]error{ch.ExternalID: nil, "": nil} {
			p.account = account
			if health, err := svc.Verify(e.ctx, e.load(ch.ID), p, "a"); err != want || health == nil || health.AccountName != "Now" {
				t.Fatalf("account %q: %+v, %v", account, health, err)
			}
		}
		p.account = "another"
		stale := e.load(ch.ID)
		if health, err := svc.Verify(e.ctx, stale, p, "a"); !errors.Is(err, credentials.ErrAccountChanged) || !errors.Is(err, credentials.ErrChannelDisconnected) || health != nil || stale.TokenStatus != domain.TokenStatusExpired {
			t.Fatalf("%+v, %v, %s", health, err, stale.TokenStatus)
		}
		if got := e.load(ch.ID).TokenStatus; got != domain.TokenStatusExpired {
			t.Fatalf("the channel is %s", got)
		}
		// A person has connected the channel again while the old token was looked at.
		old := e.load(ch.ID)
		e.connect(ch.ExternalID, cred{access: "new", refresh: "r2", expires: at(time.Hour)})
		if _, err := svc.Verify(e.ctx, old, p, "a"); !errors.Is(err, credentials.ErrOtherAccount) || errors.Is(err, credentials.ErrChannelDisconnected) {
			t.Fatal(err)
		}
		if got := e.load(ch.ID).TokenStatus; got != domain.TokenStatusActive {
			t.Fatalf("the channel that was connected again is %s", got)
		}
	})
}

func TestRevokeRemovedChannel(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		p := &leavable{rotatingPlatform: e.platform}
		registry, err := domain.NewPublisherRegistry(p)
		if err != nil {
			t.Fatal(err)
		}
		app := func(domain.PlatformType) (domain.OAuthApp, bool) { return domain.OAuthApp{ClientID: "client"}, true }
		remove := func(c cred) domain.ChannelCredential {
			t.Helper()
			removed, _, err := e.store.RemoveChannel(e.ctx, e.connect("", c).ID, false, time.Second)
			if err != nil {
				t.Fatal(err)
			}
			return removed
		}
		svc := credentials.New(e.store, e.cipher, registry, app, e.logger())
		if err := svc.Revoke(e.ctx, remove(cred{access: "a", refresh: "r", expires: at(time.Hour)})); err != nil {
			t.Fatal(err)
		}
		if want := []domain.TokenGrant{{AccessToken: "a", RefreshToken: "r", ExpiresAt: testNow.Add(time.Hour)}}; !reflect.DeepEqual(p.revoked, want) {
			t.Fatalf("revoked %+v, want %+v", p.revoked, want)
		}
		p.err = errors.New("POST https://platform.example/revoke?token=secret-r")
		if err := svc.Revoke(e.ctx, remove(cred{access: "a", refresh: "r"})); !errors.Is(err, credentials.ErrNotRevoked) {
			t.Fatal(err)
		}
		if log := e.logs.String(); !strings.Contains(log, "Access of a removed channel not revoked") {
			t.Fatalf("nobody can find it: %s", log)
		}
		p.err = nil
		gone, cancel := context.WithCancel(e.ctx)
		cancel()
		// Nobody could try again: neither a caller who has gone nor the end of the process stops it.
		if err := svc.Revoke(gone, remove(cred{access: "a", refresh: "r"})); err != nil || len(p.revoked) != 3 {
			t.Fatalf("the caller has gone: %v after %d calls", err, len(p.revoked))
		}
		removed, ended := remove(cred{access: "a", refresh: "r"}), make(chan error, 1)
		p.during = func(calling context.Context) {
			if end, limited := calling.Deadline(); !limited || time.Until(end) > 10*time.Second || calling.Err() != nil {
				t.Errorf("the call ends at %s (%t), %v", end, limited, calling.Err())
			}
			go func() { ended <- svc.Close(e.ctx) }()
			select {
			case err := <-ended:
				t.Error("the process did not wait")
				ended <- err
			case <-time.After(50 * time.Millisecond):
			}
		}
		if err := errors.Join(svc.Revoke(gone, removed), <-ended); err != nil || len(p.revoked) != 4 {
			t.Fatalf("while the process ends: %v after %d calls", err, len(p.revoked))
		}
		p.during = nil
		if err := svc.Revoke(e.ctx, remove(cred{access: "a", refresh: "r"})); err != nil || len(p.revoked) != 5 {
			t.Fatalf("the last request of a process that ends: %v after %d calls", err, len(p.revoked))
		}
		none := func(domain.PlatformType) (domain.OAuthApp, bool) { return domain.OAuthApp{}, false }
		if err := credentials.New(e.store, e.cipher, registry, none, e.logger()).Revoke(e.ctx, remove(cred{access: "a", refresh: "r"})); !errors.Is(err, credentials.ErrNotRevoked) || len(p.revoked) != 5 {
			t.Fatalf("without an application: %v", err)
		}
		if err := e.service(e.store).Revoke(e.ctx, remove(cred{access: "a", refresh: "r"})); !errors.Is(err, credentials.ErrNotRevoked) {
			t.Fatalf("a platform that cannot revoke: %v", err)
		}
		if log := e.logs.String(); strings.Contains(log, "secret") || strings.Contains(log, "https") {
			t.Fatalf("log holds what the platform said: %s", log)
		}
	})
}
