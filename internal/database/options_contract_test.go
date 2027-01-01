package database_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

const talkative = domain.PlatformType("TALKATIVE")

func optionsText(o domain.PlatformOptions) string {
	if o == nil {
		return "-"
	}
	raw, _ := json.Marshal(o)
	return string(raw)
}

func wantOptions(t *testing.T, what string, got, want domain.PlatformOptions) {
	t.Helper()
	same := len(got) == len(want) && (got == nil) == (len(want) == 0)
	for platform, raw := range want {
		same = same && domain.SameOptions(got[platform], raw) && len(got[platform]) > 0
	}
	if !same {
		t.Errorf("%s: options are %s, want %s", what, optionsText(got), optionsText(want))
	}
}

// A draft for YouTube may have no text: it is found by the title it is shown with, and by nothing else in its options.
func TestStoresFindDraftByYouTubeTitle(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		for title, options := range map[string]domain.PlatformOptions{
			"video": {domain.PlatformYouTube: json.RawMessage(`{"title":"Phở bò Hà Nội 100%","privacy":"private"}`), talkative: json.RawMessage(`{"title":"Bún chả"}`)},
			"plain": nil,
		} {
			if _, err := e.store.CreateLibraryItem(e.ctx, &domain.LibraryItem{Title: title, MediaType: domain.MediaTypeVideo, PlatformOptions: options}); err != nil {
				t.Fatal(err)
			}
		}
		for search, want := range map[string]int{"PHỞ BÒ": 1, "100%": 1, "100_": 0, "private": 0, "Bún": 0, "YOUTUBE": 0} {
			items, err := e.store.QueryLibraryItems(e.ctx, domain.LibraryQuery{Search: search})
			if err != nil || len(items) != want || want > 0 && items[0].Title != "video" {
				t.Errorf("%q finds %d drafts (%v), want %d", search, len(items), err, want)
			}
		}
	})
}

// Both stores keep the options of posts and library items, on every way that writes or reads them. Compared by value:
// PostgreSQL keeps neither spaces nor the order of the fields.
func TestStoresKeepOptions(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		page := e.page()
		values := []domain.PlatformOptions{
			nil,
			{},
			{rotating: json.RawMessage(`{}`)},
			{rotating: json.RawMessage(`{ "z": "<a href=\"x\">&amp;</a>", "a": "dòng\u2028mới 🎬 \\ ' $1", "n": 12345678901234567890, "f": 1.10, "l": [true, null, {"b": 1, "a": 2}] }`),
				talkative: json.RawMessage(`{"title":"Tiêu đề"}`)},
		}
		read := func(what, id string, want domain.PlatformOptions) {
			t.Helper()
			wantOptions(t, what+", read", e.read(id).PlatformOptions, want)
			list, err := e.store.QueryPosts(e.ctx, domain.PostQuery{})
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range list {
				if p.ID == id {
					wantOptions(t, what+", listed", p.PlatformOptions, want)
					return
				}
			}
			t.Errorf("%s: post is not listed", what)
		}
		var last *domain.Post
		for _, o := range values {
			last = e.duePost(page, func(p *domain.Post) { p.PlatformOptions = o })
			read("created", last.ID, o)
			batch, err := e.store.CreatePostsBatch(e.ctx, &domain.PostBatch{Kind: domain.PostBatchKindFanout}, []*domain.Post{
				{ChannelID: page.ID, Content: "x", MediaType: domain.MediaTypeNone, Status: domain.PostStatusScheduled, PlatformOptions: o, ScheduledAt: time.Now().Add(time.Hour)}})
			if err != nil {
				t.Fatal(err)
			}
			read("batch", batch[0].ID, o)
			got, err := e.store.UpdatePost(e.ctx, last.ID, domain.PostPatch{PlatformOptions: &values[3]})
			if err != nil {
				t.Fatal(err)
			}
			wantOptions(t, "updated", got.PlatformOptions, values[3])
			text := "other"
			if got, err = e.store.UpdatePost(e.ctx, last.ID, domain.PostPatch{Content: &text}); err != nil {
				t.Fatal(err)
			}
			wantOptions(t, "another field updated", got.PlatformOptions, values[3])
			if _, err = e.store.UpdatePost(e.ctx, last.ID, domain.PostPatch{PlatformOptions: &o}); err != nil {
				t.Fatal(err)
			}
			read("replaced", last.ID, o)

			item, err := e.store.CreateLibraryItem(e.ctx, &domain.LibraryItem{Content: "x", MediaType: domain.MediaTypeNone, PlatformOptions: o})
			if err != nil {
				t.Fatal(err)
			}
			wantOptions(t, "item created", item.PlatformOptions, o)
			if item, err = e.store.UpdateLibraryItem(e.ctx, item.ID, domain.LibraryPatch{Content: &text}); err != nil {
				t.Fatal(err)
			}
			wantOptions(t, "another field of the item updated", item.PlatformOptions, o)
			if item, err = e.store.UpdateLibraryItem(e.ctx, item.ID, domain.LibraryPatch{PlatformOptions: &values[3]}); err != nil {
				t.Fatal(err)
			}
			wantOptions(t, "item updated", item.PlatformOptions, values[3])
			list, err := e.store.QueryLibraryItems(e.ctx, domain.LibraryQuery{})
			if err != nil || len(list) == 0 || list[0].ID != item.ID {
				t.Fatal(len(list), err)
			}
			wantOptions(t, "item listed", list[0].PlatformOptions, values[3])
		}

		// The start gives the worker the options as well.
		if _, err := e.store.UpdatePost(e.ctx, last.ID, domain.PostPatch{PlatformOptions: &values[3]}); err != nil {
			t.Fatal(err)
		}
		e.force(last.ID, domain.PostStatusQueued, "queued", false)
		started, err := e.store.StartPost(e.ctx, last.ID, "queued", "started")
		if err != nil {
			t.Fatal(err)
		}
		wantOptions(t, "started", started.PlatformOptions, values[3])

		if e.postgres != nil {
			var missing string
			if err := e.postgres.QueryRowContext(t.Context(), `SELECT (SELECT count(*) FROM posts WHERE organization_id = $1 AND jsonb_typeof(platform_options) <> 'object')
				+ (SELECT count(*) FROM library_items WHERE organization_id = $1 AND jsonb_typeof(platform_options) <> 'object')`, e.org).Scan(&missing); err != nil || missing != "0" {
				t.Errorf("%s rows without an object (%v)", missing, err)
			}
		}
	})
}

// What a caller does with its map afterwards changes nothing that is stored.
func TestStoresKeepTheirOwnCopyOfOptions(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		value := func() domain.PlatformOptions { return domain.PlatformOptions{rotating: json.RawMessage(`{"a":1}`)} }
		var given []domain.PlatformOptions // every map that has gone in or come out
		keep := func(o domain.PlatformOptions) domain.PlatformOptions { given = append(given, o); return o }
		post := e.duePost(e.page(), func(p *domain.Post) { p.PlatformOptions = keep(value()) })
		item, err := e.store.CreateLibraryItem(e.ctx, &domain.LibraryItem{Content: "x", MediaType: domain.MediaTypeNone, PlatformOptions: keep(value())})
		if err != nil {
			t.Fatal(err)
		}
		readItem := func() domain.PlatformOptions {
			got, err := e.store.GetLibraryItem(e.ctx, item.ID)
			if err != nil {
				t.Fatal(err)
			}
			return got.PlatformOptions
		}
		check := func(what string) {
			t.Helper()
			keep(e.read(post.ID).PlatformOptions)
			keep(readItem())
			for _, o := range given {
				o[rotating] = json.RawMessage(`{"a":2}`)
			}
			wantOptions(t, "post, "+what, e.read(post.ID).PlatformOptions, value())
			wantOptions(t, "item, "+what, readItem(), value())
		}
		keep(post.PlatformOptions)
		keep(item.PlatformOptions)
		check("created")
		sent := keep(value())
		edited, err := e.store.UpdatePost(e.ctx, post.ID, domain.PostPatch{PlatformOptions: &sent})
		if err != nil {
			t.Fatal(err)
		}
		editedItem, err := e.store.UpdateLibraryItem(e.ctx, item.ID, domain.LibraryPatch{PlatformOptions: &sent})
		if err != nil {
			t.Fatal(err)
		}
		keep(edited.PlatformOptions)
		keep(editedItem.PlatformOptions)
		check("edited")
	})
}

// A value that somebody has broken by hand takes neither the lists nor the other posts away.
func TestPostgresBrokenOptions(t *testing.T) {
	onPostgres(t, func(t *testing.T, e *credEnv) {
		page, good := e.page(), domain.PlatformOptions{rotating: json.RawMessage(`{"a":1}`)}
		for _, broken := range []string{`[]`, `"x"`, `1`, `null`} {
			post := e.duePost(page, func(p *domain.Post) { p.PlatformOptions = good })
			item, err := e.store.CreateLibraryItem(e.ctx, &domain.LibraryItem{Content: "x", MediaType: domain.MediaTypeNone, PlatformOptions: good})
			if err != nil {
				t.Fatal(err)
			}
			for table, id := range map[string]string{"posts": post.ID, "library_items": item.ID} {
				if _, err := e.postgres.ExecContext(t.Context(), "UPDATE "+table+" SET platform_options = $1::jsonb WHERE id = $2", broken, id); err != nil {
					t.Fatal(err)
				}
			}
			wantOptions(t, "post with "+broken, e.read(post.ID).PlatformOptions, nil)
			if list, err := e.store.QueryPosts(e.ctx, domain.PostQuery{}); err != nil || len(list) == 0 {
				t.Fatalf("%s: %d posts, %v", broken, len(list), err)
			}
			if list, err := e.store.QueryLibraryItems(e.ctx, domain.LibraryQuery{}); err != nil || len(list) == 0 || list[0].PlatformOptions != nil {
				t.Fatalf("%s: %d items, %v", broken, len(list), err)
			}
			if got, err := e.store.UpdatePost(e.ctx, post.ID, domain.PostPatch{PlatformOptions: &good}); err != nil {
				t.Fatal(err)
			} else {
				wantOptions(t, "repaired", got.PlatformOptions, good)
			}
		}
	})
}

// Migrations 000019 and 000020 add one column each: every row keeps its values and gets {}, the table is not rewritten,
// the statements of the previous image go on working, a busy table is left as it was, and no other table is locked.
func TestPostgresOptionsMigrations(t *testing.T) {
	onPostgres(t, func(t *testing.T, e *credEnv) {
		page := e.page()
		for _, status := range postStatuses {
			e.force(e.duePost(page, func(p *domain.Post) { p.Content = status }).ID, status, "run", false)
			if _, err := e.store.CreateLibraryItem(e.ctx, &domain.LibraryItem{Content: status, MediaType: domain.MediaTypeNone}); err != nil {
				t.Fatal(err)
			}
		}
		one := func(query string, args ...any) string {
			t.Helper()
			var got string
			if err := e.postgres.QueryRowContext(t.Context(), query, args...).Scan(&got); err != nil {
				t.Fatal(query, err)
			}
			return got
		}
		// The columns the previous image names when it writes a row.
		previous := map[string]string{
			"posts": `INSERT INTO posts (organization_id, channel_id, content, link_url, media_type, media_urls, status, queue_tier, scheduled_at, max_retries, created_by, delete_after_publish, publish_run)
				VALUES ($1, '` + page.ID + `', 'previous image', '', 'NONE', '[]'::jsonb, 'DRAFT', 'FAST', NOW(), 3, 'x', FALSE, '') RETURNING id::text`,
			"library_items": `INSERT INTO library_items (organization_id, title, content, link_url, media_type, media_urls, created_by)
				VALUES ($1, '', 'previous image', '', 'NONE', '[]'::jsonb, 'x') RETURNING id::text`,
		}
		for version, table := range map[string]string{"000019": "posts", "000020": "library_items"} {
			t.Run(table, func(t *testing.T) {
				other := map[string]string{"posts": "library_items", "library_items": "posts"}[table]
				up, down := migration(t, version)
				t.Cleanup(func() { _, _ = e.postgres.Exec(up) })
				has := func() bool {
					t.Helper()
					column := one("SELECT COALESCE(max(data_type || ', nullable ' || is_nullable), '') FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = $1 AND column_name = 'platform_options'", table)
					if column != "" && column != "jsonb, nullable NO" {
						t.Errorf("the column is %s", column)
					}
					return column != ""
				}
				rows := func() string {
					return one("SELECT string_agg((to_jsonb(r) - 'platform_options')::text, E'\n' ORDER BY id) FROM "+table+" r WHERE organization_id = $1", e.org)
				}
				before := rows()
				// A limit of the database: the driver does not look at contexts, and a migration without its own would hang here.
				within := func(limit, migration string) error {
					_, err := e.postgres.ExecContext(t.Context(), "SET LOCAL statement_timeout = '"+limit+"';\n"+migration)
					return err
				}
				// Somebody reads the table and does not end: the migration gives up and has changed nothing.
				busy := func(migration string) {
					t.Helper()
					had := has()
					reader, err := e.postgres.BeginTx(t.Context(), nil)
					if err != nil {
						t.Fatal(err)
					}
					defer reader.Rollback()
					if _, err := reader.Exec("LOCK TABLE " + table + " IN ACCESS SHARE MODE"); err != nil {
						t.Fatal(err)
					}
					start := time.Now()
					err = within("15s", migration)
					if waited := time.Since(start); err == nil || !strings.Contains(err.Error(), "lock timeout") || waited < 4*time.Second {
						t.Fatalf("busy table: %v after %s", err, waited)
					}
					if err := reader.Rollback(); err != nil {
						t.Fatal(err)
					}
					if has() != had || rows() != before {
						t.Fatal("the migration that gave up has changed something")
					}
				}
				busy(down)
				e.exec(down)
				e.exec(down) // again, as after a rollback that was cut
				if has() || rows() != before {
					t.Fatal("down kept the column or changed a row")
				}
				file := one("SELECT pg_relation_filenode($1::regclass)::text", table)
				busy(up)

				// Nobody can use the other table meanwhile: this one does not mind.
				blocker, err := e.postgres.BeginTx(t.Context(), nil)
				if err != nil {
					t.Fatal(err)
				}
				defer blocker.Rollback()
				if _, err := blocker.Exec("LOCK TABLE " + other + " IN ACCESS EXCLUSIVE MODE"); err != nil {
					t.Fatal(err)
				}
				if err := within("4s", up); err != nil {
					t.Fatalf("with %s locked: %v", other, err)
				}
				if err := blocker.Rollback(); err != nil {
					t.Fatal(err)
				}
				e.exec(up) // again

				if !has() || rows() != before {
					t.Fatal("up added no column or changed a row")
				}
				if got := one("SELECT pg_relation_filenode($1::regclass)::text", table); got != file {
					t.Error("the table was rewritten")
				}
				if got := one("SELECT string_agg(DISTINCT platform_options::text, ' ') FROM "+table+" WHERE organization_id = $1", e.org); got != "{}" {
					t.Errorf("existing rows have %q", got)
				}
				id := one(previous[table], e.org)
				if got := one("SELECT platform_options::text FROM "+table+" WHERE id = $1::uuid", id); got != "{}" {
					t.Errorf("a row of the previous image has %q", got)
				}
				e.exec("DELETE FROM "+table+" WHERE id = $1::uuid", id)
			})
		}
	})
}
