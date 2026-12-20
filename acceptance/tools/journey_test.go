//go:build acceptance

// Journeys: the tools chained the way a real session chains them, against
// state the server changes underneath, across users, and repeated. The
// per-tool tests prove each tool answers; these prove that what one tool
// changed is what the next one sees, and that the server did what the tool
// said it did - a 200 from Audiobookshelf is not proof, so every write here
// is read back.
package tools_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katbyte/abs-mcp/acceptance/internal/podcastfeed"
	"github.com/katbyte/abs-mcp/sdk/abs"
	"github.com/katbyte/abs-mcp/tools"
	"github.com/katbyte/go-kt/mcp/acctest"
	"github.com/katbyte/go-kt/mcp/server"
	"github.com/katbyte/pandorest/client"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// rawJSON calls the server directly with a token, for the reads a journey
// uses to check the server's own state rather than a tool's account of it.
func rawJSON(method, path, token string, body any) (status int, out any, err error) {
	var in io.Reader
	if body != nil {
		var b []byte
		if b, err = json.Marshal(body); err != nil {
			return 0, nil, err
		}
		in = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, os.Getenv("ABS_SERVER")+path, in)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = res.Body.Close() }()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		return res.StatusCode, nil, err
	}
	if len(raw) > 0 && json.Unmarshal(raw, &out) != nil {
		out = string(raw)
	}

	return res.StatusCode, out, nil
}

// adminGet reads a server route as the suite's admin key, failing the test
// on anything but a 200.
func adminGet(t *testing.T, path string) any {
	t.Helper()

	status, out, err := rawJSON(http.MethodGet, path, os.Getenv("ABS_TOKEN"), nil)
	if err != nil || status != http.StatusOK {
		t.Fatalf("GET %s: HTTP %d %v %v", path, status, err, out)
	}

	return out
}

// adminClient is the SDK on the suite's admin key, for the setup a journey
// needs that no tool offers: users, playback sessions, deleting a library.
func adminClient(t *testing.T) *abs.Client {
	t.Helper()

	if !suite.Ready {
		t.Skip(suite.NotReady)
	}
	c, err := connect(os.Getenv("ABS_TOKEN"))
	if err != nil {
		t.Fatal(err)
	}

	return c
}

// libraryID names a seeded library's id.
func libraryID(t *testing.T, name string) string {
	t.Helper()

	for _, l := range acctest.Rows(t, suite.Call(t, "library_list", nil)["libraries"], "libraries") {
		if l["name"] == name {
			return acctest.Str(l["id"])
		}
	}
	t.Fatalf("no library named %s", name)

	return ""
}

// itemID resolves a title in one library to its id through the tools.
func itemID(t *testing.T, library, title string) string {
	t.Helper()

	id := acctest.Str(suite.Call(t, "item_get", map[string]any{"library": library, "item": title})["id"])
	if id == "" {
		t.Fatalf("no id for %s in %s", title, library)
	}

	return id
}

// eventually retries a cleanup step: a delete can fail while the server is
// mid-scan. It reports, rather than silently leaving state for later tests.
func eventually(t *testing.T, what string, fn func() error) {
	t.Helper()

	var err error
	for range 10 {
		if err = fn(); err == nil {
			return
		}
		time.Sleep(time.Second)
	}
	t.Errorf("%s never succeeded: %v", what, err)
}

// waitIdle polls server_tasks until nothing is running, having seen the
// task start when started is true.
func waitIdle(t *testing.T) {
	t.Helper()

	for range 60 {
		running := 0
		for _, task := range acctest.Rows(t, suite.Call(t, "server_tasks", nil)["tasks"], "tasks") {
			if task["status"] == "running" {
				running++
			}
		}
		if running == 0 {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatal("the server never went idle")
}

// userSession is an account of its own with an API key and an MCP session
// wired to that key, so a journey can act as someone other than the admin.
// Its calls are counted in a suite of its own, apart from the admin's: what
// the coverage check wants is every tool answering the harness's session.
type userSession struct {
	ID, Name, Token string
	suite           *acctest.Suite
}

// call invokes a tool as this user.
func (u *userSession) call(t *testing.T, name string, args map[string]any) map[string]any {
	t.Helper()

	out, err := u.suite.Invoke(name, args)
	if err != nil {
		t.Fatalf("as %s: %v", u.Name, err)
	}

	return out
}

// callErr invokes a tool as this user, expecting it to fail.
func (u *userSession) callErr(t *testing.T, name string, args map[string]any) string {
	t.Helper()

	out, err := u.suite.Invoke(name, args)
	if err == nil {
		t.Fatalf("as %s: %s unexpectedly succeeded: %v", u.Name, name, out)
	}

	return err.Error()
}

// newUser creates a non-admin account, activates it with a login, gives it an
// API key and an MCP server of its own, and removes all of it afterwards.
func newUser(t *testing.T, username string, create abs.UserCreateRequest) *userSession {
	t.Helper()

	return newUserWith(t, username, create, tools.Options{})
}

// newUserWith is newUser with the account's MCP server registering the tools
// opts allows, such as the delete tools.
func newUserWith(t *testing.T, username string, create abs.UserCreateRequest, opts tools.Options) *userSession {
	t.Helper()

	admin := adminClient(t)
	user, key := newAccount(t, admin, username, create)
	gen, err := connect(key)
	if err != nil {
		t.Fatal(err)
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: "abs-mcp", Version: "test"}, &mcp.ServerOptions{Capabilities: server.FixedTools()})
	if _, err := tools.RegisterAll(srv, gen, opts); err != nil {
		t.Fatal(err)
	}
	connected, err := acctest.Connect(ctx, srv)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = connected.Session.Close() })

	return &userSession{ID: string(user), Name: username, Token: key, suite: connected}
}

// newAccount makes an account, one an earlier run that died left by that name taken away first, logs it in once so the server takes a key
// for it, and gives it a key; both go when the test ends. It answers the account's id and key.
func newAccount(t *testing.T, admin *abs.Client, username string, create abs.UserCreateRequest) (user abs.UserID, key string) {
	t.Helper()

	existing, err := client.Record(admin.UserFindAll(ctx))
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range existing.Users {
		if u.Username == username {
			_, _ = admin.UserDelete(ctx, u.Id)
		}
	}
	create.Username, create.Password, create.IsActive = username, username+"-password", new(true)
	if create.Type == "" {
		create.Type = "user"
	}
	made, err := client.Record(admin.UserCreate(ctx, create))
	if err != nil {
		t.Fatalf("creating %s: %v", username, err)
	}
	user = made.User.Id
	t.Cleanup(func() {
		eventually(t, "deleting user "+username, func() error { return errorOf(admin.UserDelete(context.WithoutCancel(ctx), user)) })
	})
	// an API key for an account that has never logged in is refused
	if err := login(username, username+"-password"); err != nil {
		t.Fatalf("activating %s: %v", username, err)
	}
	issued, err := client.Record(admin.ApiKeyCreate(ctx, abs.ApiKeyCreateRequest{Name: username, UserId: user, IsActive: new(true)}))
	if err != nil {
		t.Fatalf("an api key for %s: %v", username, err)
	}
	t.Cleanup(func() { _, _ = admin.ApiKeyDelete(context.WithoutCancel(ctx), string(issued.ApiKey.Id)) })

	return user, issued.ApiKey.ApiKey
}

// --- journey 5: lookups change nothing ------------------------------------

// snapshot is the server's state as its own routes report it: every item in
// full, every user with their progress and bookmarks, collections, playlists,
// series, authors, filter data and the server-wide vocabulary. The volatile
// bookkeeping every request moves (a user's lastSeen) is left out.
func snapshot(t *testing.T) map[string]any {
	t.Helper()

	snap := map[string]any{}
	libs := acctest.RowsOfAny(object(adminGet(t, "/api/libraries"))["libraries"])
	snap["libraries"] = libs
	for _, l := range libs {
		lib := object(l)
		id := acctest.Str(lib["id"])
		name := acctest.Str(lib["name"])

		listing := object(adminGet(t, "/api/libraries/"+id+"/items?limit=500"))
		results := acctest.RowsOfAny(listing["results"])
		ids := make([]string, 0, len(results))
		for _, r := range results {
			ids = append(ids, acctest.Str(object(r)["id"]))
		}
		slices.Sort(ids)
		var expanded any = []any{}
		if len(ids) > 0 {
			status, out, err := rawJSON(http.MethodPost, "/api/items/batch/get", os.Getenv("ABS_TOKEN"), map[string]any{"libraryItemIds": ids})
			if err != nil || status != http.StatusOK {
				t.Fatalf("batch get for %s: HTTP %d %v", name, status, err)
			}
			expanded = out
		}
		snap[name+"/items"] = expanded
		snap[name+"/filterdata"] = adminGet(t, "/api/libraries/"+id+"/filterdata")
		snap[name+"/series"] = adminGet(t, "/api/libraries/"+id+"/series?limit=500")
		snap[name+"/authors"] = adminGet(t, "/api/libraries/"+id+"/authors")
		snap[name+"/collections"] = adminGet(t, "/api/libraries/"+id+"/collections")
		snap[name+"/playlists"] = adminGet(t, "/api/libraries/"+id+"/playlists")
		snap[name+"/narrators"] = adminGet(t, "/api/libraries/"+id+"/narrators")
	}
	users := acctest.RowsOfAny(object(adminGet(t, "/api/users"))["users"])
	for _, u := range users {
		id := acctest.Str(object(u)["id"])
		full := object(adminGet(t, "/api/users/"+id))
		delete(full, "lastSeen")
		snap["user/"+id] = full
	}
	snap["tags"] = adminGet(t, "/api/tags")
	snap["genres"] = adminGet(t, "/api/genres")
	snap["sessions"] = adminGet(t, "/api/sessions?itemsPerPage=100")

	return snap
}

// diff lists the paths where two decoded JSON values differ.
func diff(path string, a, b any) []string {
	switch av := a.(type) {
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok {
			return []string{path}
		}
		keys := map[string]bool{}
		for k := range av {
			keys[k] = true
		}
		for k := range bv {
			keys[k] = true
		}
		var out []string
		for k := range keys {
			out = append(out, diff(path+"."+k, av[k], bv[k])...)
		}
		slices.Sort(out)
		return out
	case []any:
		bv, ok := b.([]any)
		if !ok || len(av) != len(bv) {
			return []string{fmt.Sprintf("%s (length %d -> %v)", path, len(av), lenOf(b))}
		}
		var out []string
		for i := range av {
			out = append(out, diff(fmt.Sprintf("%s[%d]", path, i), av[i], bv[i])...)
		}
		return out
	default:
		if fmt.Sprint(a) != fmt.Sprint(b) {
			return []string{fmt.Sprintf("%s: %v -> %v", path, a, b)}
		}
		return nil
	}
}

func lenOf(v any) any {
	if l, ok := v.([]any); ok {
		return len(l)
	}
	return v
}

// readCall is one read-only tool call a journey makes, and whether an error
// from it is expected (a podcast with no feed has no feed to read).
type readCall struct {
	tool   string
	args   map[string]any
	mayErr bool
}

// Every read-only tool, run over every kind of fixture - with the lookups
// that ask a provider, the audits, the stats and the history - and the
// server's state read before and after must be identical. This is what makes
// --read-only trustworthy: a tool annotated read-only that writes would
// change the snapshot. A new read-only tool fails the test until it is added
// here.
func TestJourneyLookupsChangeNothing(t *testing.T) {
	requireProviders(t)

	// something to look at in the organise tools
	suite.Call(t, "collection_create", map[string]any{"library": "Fiction", "name": "Zzyzx Lookup Collection", "items": []any{"Foundation"}})
	t.Cleanup(func() { suite.Call(t, "collection_delete", map[string]any{"collection": "Zzyzx Lookup Collection"}) })
	suite.Call(t, "playlist_create", map[string]any{"library": "Fiction", "name": "Zzyzx Lookup Playlist", "entries": []any{map[string]any{"item": "Foundation"}}})
	t.Cleanup(func() { suite.Call(t, "playlist_delete", map[string]any{"playlist": "Zzyzx Lookup Playlist"}) })
	episodes := acctest.Rows(t, suite.Call(t, "podcast_episodes", map[string]any{"item": "Behind the Bastards"})["episodes"], "episodes")
	if len(episodes) == 0 {
		t.Fatal("no podcast episode to look at")
	}
	episode := acctest.Str(episodes[0]["id"])
	waitIdle(t)

	calls := []readCall{
		{tool: "server_info"},
		{tool: "library_list"},
		{tool: "library_get", args: map[string]any{"library": "Messy"}},
		{tool: "library_items", args: map[string]any{"library": "Messy", "limit": 50}},
		{tool: "library_search", args: map[string]any{"query": "Foundation"}},
		{tool: "library_filters", args: map[string]any{"library": "Messy"}},
		{tool: "library_recent"},
		{tool: "item_get", args: map[string]any{"library": "Fiction", "item": "Foundation", "files": true, "chapters": true}},
		{tool: "item_get", args: map[string]any{"item": "Behind the Bastards"}},
		// the seeded books are a second long, too short to compare by ear
		{tool: "item_compare_audio", args: map[string]any{"library": "Fiction", "item": "Foundation", "other": "Second Foundation"}, mayErr: true},
		{tool: "author_list", args: map[string]any{"library": "Messy"}},
		{tool: "author_get", args: map[string]any{"library": "Fiction", "author": "Isaac Asimov"}},
		{tool: "author_match", args: map[string]any{"library": "Fiction", "author": "Isaac Asimov", "query": "Isaac Asimov"}},
		{tool: "series_list"},
		{tool: "series_get", args: map[string]any{"library": "Fiction", "series": "Foundation"}},
		{tool: "narrator_list", args: map[string]any{"library": "Messy"}},
		{tool: "server_tags"},
		{tool: "item_match", args: map[string]any{"item": "Second Foundation", "providers": []any{"audible"}, "title": "Second Foundation", "author": "Isaac Asimov"}},
		{tool: "item_match_batch", args: map[string]any{"library": "Fiction", "filter": "series:Foundation", "providers": []any{"audible"}, "candidates": 2}},
		{tool: "item_cover_search", args: map[string]any{"item": "Foundation and Empire", "providers": []any{"audible"}, "title": "Foundation and Empire", "author": "Isaac Asimov"}},
		{tool: "audit_all", args: map[string]any{"library": "Messy", "deep": true}},
		{tool: "audit_authors", args: map[string]any{"library": "Messy"}},
		{tool: "audit_chapters", args: map[string]any{"library": "Messy"}},
		{tool: "audit_covers", args: map[string]any{"library": "Messy", "banner": true}},
		{tool: "audit_duplicates", args: map[string]any{"library": "Messy"}},
		{tool: "audit_genres", args: map[string]any{"library": "Messy"}},
		{tool: "audit_issues", args: map[string]any{"library": "Messy"}},
		{tool: "audit_matched", args: map[string]any{"library": "Messy", "providers": []any{"audible"}, "fields": true}},
		{tool: "audit_missing", args: map[string]any{"library": "Messy", "field": "description"}},
		{tool: "audit_narrators", args: map[string]any{"library": "Messy"}},
		{tool: "audit_no_audio", args: map[string]any{"library": "Messy"}},
		{tool: "audit_path", args: map[string]any{"library": "Messy", "files": true}},
		{tool: "audit_podcasts", args: map[string]any{"library": "Podcasts"}},
		{tool: "audit_series", args: map[string]any{"library": "Messy", "articles": true}},
		{tool: "audit_spelling", args: map[string]any{"library": "Messy"}},
		{tool: "audit_unembedded", args: map[string]any{"library": "Messy"}},
		{tool: "audit_unmatched", args: map[string]any{"library": "Messy"}},
		// playing the files as well as reading their containers
		{tool: "audit_unplayable", args: map[string]any{"library": "Messy", "decode": true}},
		// the seeded books are a second long, too short to search a store for
		{tool: "audit_abridged", args: map[string]any{"library": "Messy"}},
		{tool: "audit_whitespace", args: map[string]any{"library": "Messy"}},
		{tool: "collection_list"},
		{tool: "collection_get", args: map[string]any{"collection": "Zzyzx Lookup Collection"}},
		{tool: "playlist_list"},
		{tool: "playlist_get", args: map[string]any{"playlist": "Zzyzx Lookup Playlist"}},
		{tool: "podcast_episodes", args: map[string]any{"item": "Behind the Bastards"}},
		{tool: "podcast_episode_get", args: map[string]any{"item": "Behind the Bastards", "episode": episode}},
		{tool: "podcast_downloads", args: map[string]any{"library": "Podcasts"}},
		// the seeded shows were laid out on disk, so they have no feed to read
		{tool: "podcast_feed_episodes", args: map[string]any{"item": "Behind the Bastards"}, mayErr: true},
		{tool: "podcast_search", args: map[string]any{"query": podcastfeed.Title, "limit": 5}},
		{tool: "user_get"},
		{tool: "user_list"},
		{tool: "user_in_progress"},
		{tool: "user_progress_get", args: map[string]any{"library": "Fiction", "item": "Foundation"}},
		{tool: "user_bookmarks"},
		{tool: "user_history"},
		{tool: "user_stats"},
		{tool: "user_stats", args: map[string]any{"year": 2026}},
		{tool: "user_stats", args: map[string]any{"year": 2026, "server": true}},
		{tool: "server_sessions"},
		{tool: "server_tasks"},
		{tool: "server_tasks", args: map[string]any{"log": true, "level": "debug"}},
		{tool: "server_backups"},
		{tool: "feed_list"},
	}
	// previews promise the same: they decide and change nothing
	previews := []readCall{
		{tool: "item_match_apply", args: map[string]any{"library": "Messy", "item": "Foundation (Unabridged)", "providers": []any{"audible"}, "asin": "B003D8W5VS", "smart": true}},
		{tool: "item_match_apply_batch", args: map[string]any{"matches": []any{map[string]any{"item": "Foundation (Unabridged)", "asin": "B003D8W5VS"}}, "providers": []any{"audible"}, "smart": true}},
		{tool: "item_embed_metadata", args: map[string]any{"library": "Messy", "item": "Guards! Guards!", "m4b": true}},
		{tool: "item_delete", args: map[string]any{"library": "Messy", "item": "The Egg", "file": "notes .txt"}},
		// the e-readers the account can send to, and nothing sent
		{tool: "item_send_ebook", args: map[string]any{"library": "Fiction", "item": "Foundation"}},
	}

	// every read-only tool the server registers must be in the list
	res, err := suite.Session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range res.Tools {
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			continue
		}
		if !slices.ContainsFunc(calls, func(c readCall) bool { return c.tool == tool.Name }) {
			t.Errorf("%s is read-only but this journey does not call it", tool.Name)
		}
	}

	before := snapshot(t)
	for _, c := range slices.Concat(calls, previews) {
		if _, err := suite.Invoke(c.tool, c.args); err != nil && !c.mayErr {
			t.Errorf("%s %v: %v", c.tool, c.args, err)
		}
	}
	waitIdle(t)

	if changed := diff("", before, snapshot(t)); len(changed) > 0 {
		t.Errorf("the lookups changed the server:\n  %s", strings.Join(changed, "\n  "))
	}
}

// --- journey 1: edits while a library scan runs ------------------------------

// A scan that re-reads every book in a library, with a collection, a playlist
// and item edits made while it runs. In Emby a scan saved playlists as it had
// found them and lost the adds; here the final state is read back once the
// server is idle, entry by entry.
func TestJourneyEditsDuringAScan(t *testing.T) {
	data := dataDir()
	if data == "" {
		t.Skip("ABS_TEST_DATA is not set")
	}

	// every file looks changed, so the scan updates each book rather than
	// skipping it as untouched
	future := time.Now().Add(time.Minute)
	if err := filepath.WalkDir(filepath.Join(data, "messy"), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		return os.Chtimes(p, future, future) //nolint:gosec // files this test wrote, in its own folder
	}); err != nil {
		t.Fatal(err)
	}

	ids := map[string]string{}
	for _, it := range acctest.Rows(t, suite.Call(t, "library_items", map[string]any{"library": "Messy", "limit": 100})["items"], "items") {
		ids[acctest.Str(it["path"])] = acctest.Str(it["id"])
	}
	id := func(relPath string) string {
		if ids[relPath] == "" {
			t.Fatalf("no book at %s", relPath)
		}
		return ids[relPath]
	}
	mort, sourcery := id("Terry Pratchett/Discworld - 04 - Mort"), id("Terry Pratchett/Discworld - 05 - Sourcery")
	eric, reaper := id("Discworld - 09 - Eric.m4b"), id("Terry Pratchett/Discworld - 11 - Reaper Man")
	wyrd, witches, rites := id("Terry Pratchett/Discworld - 06 - Wyrd Sisters"), id("Terry Pratchett/Discworld - 12 - Witches Abroad"), id("Terry Pratchett/Discworld - 03 - Equal Rites")
	colour := id("Terry Pratchett/Discworld - 01 - The Colour of Magic")

	t.Cleanup(func() {
		waitIdle(t)
		eventually(t, "deleting the scan collection", func() error {
			_, err := suite.Invoke("collection_delete", map[string]any{"collection": "Zzyzx Scan Shelf"})
			return err
		})
		eventually(t, "deleting the scan playlist", func() error {
			_, err := suite.Invoke("playlist_delete", map[string]any{"playlist": "Zzyzx Scan Queue"})
			return err
		})
		suite.Call(t, "item_edit", map[string]any{"item": colour, "remove_tags": []any{"zzyzx-scan"}, "remove_series": []any{"Zzyzx Scan Saga"}})
		suite.Call(t, "series_edit", map[string]any{"library": "Messy", "series": "Discworld", "description": " "})
	})

	suite.Call(t, "library_scan", map[string]any{"library": "Messy"})

	// while it runs
	suite.Call(t, "collection_create", map[string]any{"library": "Messy", "name": "Zzyzx Scan Shelf", "items": []any{mort, sourcery}})
	suite.Call(t, "collection_edit", map[string]any{"collection": "Zzyzx Scan Shelf", "add_items": []any{eric, reaper}})
	suite.Call(t, "collection_edit", map[string]any{"collection": "Zzyzx Scan Shelf", "remove_items": []any{sourcery}})
	suite.Call(t, "playlist_create", map[string]any{"library": "Messy", "name": "Zzyzx Scan Queue", "entries": []any{map[string]any{"item": wyrd}}})
	suite.Call(t, "playlist_edit", map[string]any{"playlist": "Zzyzx Scan Queue", "add_entries": []any{map[string]any{"item": witches}, map[string]any{"item": rites}}})
	suite.Call(t, "playlist_edit", map[string]any{"playlist": "Zzyzx Scan Queue", "remove_entries": []any{map[string]any{"item": wyrd}}})
	suite.Call(t, "item_edit", map[string]any{"item": colour, "add_tags": []any{"zzyzx-scan"}, "add_series": []any{"Zzyzx Scan Saga #1"}})
	suite.Call(t, "series_edit", map[string]any{"library": "Messy", "series": "Discworld", "description": "Zzyzx: edited mid-scan"})

	waitIdle(t)

	// and afterwards, everything is as it was left
	col := suite.Call(t, "collection_get", map[string]any{"collection": "Zzyzx Scan Shelf"})
	held := acctest.Rows(t, col["items"], "items")
	colIDs, colTitles := make([]string, 0, len(held)), make([]string, 0, len(held))
	for _, b := range held {
		colIDs = append(colIDs, acctest.Str(b["id"]))
		colTitles = append(colTitles, acctest.Str(b["title"]))
	}
	// the created book first; a batch add lands in the server's own order,
	// not the order it was asked in
	if len(colIDs) != 3 || colIDs[0] != mort || !slices.Contains(colIDs, eric) || !slices.Contains(colIDs, reaper) {
		t.Errorf("collection = %v, want Mort, then Eric and Reaper Man", colTitles)
	}
	pl := suite.Call(t, "playlist_get", map[string]any{"playlist": "Zzyzx Scan Queue"})
	entries := acctest.Rows(t, pl["entries"], "entries")
	plIDs := make([]string, 0, len(entries))
	for _, e := range entries {
		plIDs = append(plIDs, acctest.Str(object(e["item"])["id"]))
	}
	if !slices.Equal(plIDs, []string{witches, rites}) {
		t.Errorf("playlist = %v, want Witches Abroad then Equal Rites", plIDs)
	}
	book := suite.Call(t, "item_get", map[string]any{"item": colour})
	if tags := acctest.Strs(t, book["tags"], "tags"); !slices.Contains(tags, "zzyzx-scan") {
		t.Errorf("tags = %v, want the tag added mid-scan", tags)
	}
	if series := acctest.Strs(t, book["series"], "series"); !slices.Contains(series, "Zzyzx Scan Saga #1") || !slices.Contains(series, "Discworld #01") {
		t.Errorf("series = %v, want the added series beside Discworld #01", series)
	}
	if d := acctest.Str(suite.Call(t, "series_get", map[string]any{"library": "Messy", "series": "Discworld"})["description"]); d != "Zzyzx: edited mid-scan" {
		t.Errorf("series description = %q", d)
	}
	// the scan re-read every book without re-titling any from its folder
	if total := acctest.Num(t, suite.Call(t, "library_items", map[string]any{"library": "Messy", "limit": 1})["total"], "total"); total != len(messyBooks) {
		t.Errorf("Messy has %d books after the scan, want %d", total, len(messyBooks))
	}
	if title := suite.Call(t, "item_get", map[string]any{"item": id("Terry Pratchett/Discworld - 07 - Pyramids")})["title"]; title != "Small Gods" {
		t.Errorf("the scan re-titled Small Gods from its folder: %v", title)
	}
}

// --- journey 4: audit_all is each audit ----------------------------------------

// audit_all's counts, for every library and for the whole server, match what
// each audit reports when run alone, row by row; every audit it calls clean
// finds nothing alone; and what it scanned is every item there is.
func TestJourneyAuditAllIsEachAudit(t *testing.T) {
	requireProviders(t)

	for _, library := range []string{"Fiction", "Non-Fiction", "Podcasts", "Messy", ""} {
		t.Run("library "+strings.Trim(library+" ", " ")+"/", func(t *testing.T) {
			args := func(extra map[string]any) map[string]any {
				out := map[string]any{}
				if library != "" {
					out["library"] = library
				}
				maps.Copy(out, extra)
				return out
			}
			all := suite.Call(t, "audit_all", args(map[string]any{"deep": true}))

			items := 0
			for _, l := range libraries {
				if library == "" || l.Name == library {
					items += acctest.Num(t, suite.Call(t, "library_items", map[string]any{"library": l.Name, "limit": 1})["total"], "total")
				}
			}
			if scanned := acctest.Num(t, all["items_scanned"], "items_scanned"); scanned != items {
				t.Errorf("items_scanned = %d, want every item, %d", scanned, items)
			}

			total := 0
			for _, row := range acctest.Rows(t, all["audits"], "audits") {
				name := acctest.Str(row["audit"])
				field := acctest.Str(row["field"])
				found := acctest.Num(t, row["found"], "found")
				total += found
				extra := map[string]any{}
				if field != "" {
					extra["field"] = field
				}
				out, err := suite.Invoke(name, args(extra))
				if err != nil {
					t.Errorf("%s %s: audit_all counts %d, the audit alone fails: %v", name, field, found, err)
					continue
				}
				if got := acctest.Num(t, out["total_findings"], "total_findings"); got != found {
					t.Errorf("%s %s: audit_all says %d, the audit says %d", name, field, found, got)
				}
			}
			if sum := acctest.Num(t, all["total_findings"], "total_findings"); sum != total {
				t.Errorf("total_findings = %d, the rows add up to %d", sum, total)
			}
			for _, name := range acctest.Strs(t, all["clean"], "clean") {
				// a clean audit_missing field is listed as "audit_missing <field>"
				tool, field, _ := strings.Cut(name, " ")
				extra := map[string]any{}
				if field != "" {
					extra["field"] = field
				}
				out, err := suite.Invoke(tool, args(extra))
				if err != nil {
					t.Errorf("%s is clean in audit_all, the audit alone fails: %v", name, err)
					continue
				}
				if got := acctest.Num(t, out["total_findings"], "total_findings"); got != 0 {
					t.Errorf("%s is clean in audit_all, the audit finds %d", name, got)
				}
			}
		})
	}
}

// --- journey 8: writes done twice ----------------------------------------------

// Every write that can be repeated is repeated, and the second call changes
// nothing, or says exactly what it did: the server answers 200 to adding what
// a collection holds and to removing what it does not, and changes nothing.
func TestJourneyWritesDoneTwice(t *testing.T) {
	if !suite.Ready {
		t.Skip(suite.NotReady)
	}

	t.Run("progress finished twice", func(t *testing.T) {
		t.Cleanup(func() {
			_, _ = suite.Invoke("user_progress_set", map[string]any{"remove": true, "library": "Fiction", "item": "City of Golden Shadow"})
		})
		first := suite.Call(t, "user_progress_set", map[string]any{"library": "Fiction", "item": "City of Golden Shadow", "finished": true})
		second := suite.Call(t, "user_progress_set", map[string]any{"library": "Fiction", "item": "City of Golden Shadow", "finished": true})
		p1 := object(first["progress"])
		p2 := object(second["progress"])
		if p1["progress_id"] != p2["progress_id"] || p1["finished_at"] != p2["finished_at"] {
			t.Errorf("finishing a finished book changed its record: %v then %v", p1, p2)
		}
		if done := acctest.BoolOf(suite.Call(t, "user_progress_set", map[string]any{"remove": true, "library": "Fiction", "item": "City of Golden Shadow"})["removed"]); !done {
			t.Error("the first removal removed nothing")
		}
		if done := acctest.BoolOf(suite.Call(t, "user_progress_set", map[string]any{"remove": true, "library": "Fiction", "item": "City of Golden Shadow"})["removed"]); done {
			t.Error("the second removal said it removed something")
		}
	})

	t.Run("a book a collection holds, added and removed twice", func(t *testing.T) {
		suite.Call(t, "collection_create", map[string]any{"library": "Fiction", "name": "Zzyzx Twice Shelf", "items": []any{"Foundation", "Second Foundation"}})
		t.Cleanup(func() { suite.Call(t, "collection_delete", map[string]any{"collection": "Zzyzx Twice Shelf"}) })

		out := suite.Call(t, "collection_edit", map[string]any{"collection": "Zzyzx Twice Shelf", "add_items": []any{"Foundation"}})
		if got := acctest.Strs(t, out["already_held"], "already_held"); !slices.Equal(got, []string{"Foundation"}) || out["added"] != nil {
			t.Errorf("adding a held book: %v", out)
		}
		removed := suite.Call(t, "collection_edit", map[string]any{"collection": "Zzyzx Twice Shelf", "remove_items": []any{"Second Foundation"}})
		again := suite.Call(t, "collection_edit", map[string]any{"collection": "Zzyzx Twice Shelf", "remove_items": []any{"Second Foundation"}})
		if !slices.Equal(acctest.Strs(t, removed["removed"], "removed"), []string{"Second Foundation"}) || !slices.Equal(acctest.Strs(t, again["not_held"], "not_held"), []string{"Second Foundation"}) {
			t.Errorf("removing twice: %v then %v", removed, again)
		}
		if n := len(acctest.Rows(t, suite.Call(t, "collection_get", map[string]any{"collection": "Zzyzx Twice Shelf"})["items"], "items")); n != 1 {
			t.Errorf("the collection holds %d books, want 1", n)
		}
	})

	t.Run("a playlist entry, added and removed twice", func(t *testing.T) {
		suite.Call(t, "playlist_create", map[string]any{"library": "Fiction", "name": "Zzyzx Twice Queue", "entries": []any{map[string]any{"item": "Foundation"}, map[string]any{"item": "Leviathan Wakes"}}})
		t.Cleanup(func() { suite.Call(t, "playlist_delete", map[string]any{"playlist": "Zzyzx Twice Queue"}) })

		first := suite.Call(t, "playlist_edit", map[string]any{"playlist": "Zzyzx Twice Queue", "add_entries": []any{map[string]any{"item": "Abaddon's Gate"}}})
		second := suite.Call(t, "playlist_edit", map[string]any{"playlist": "Zzyzx Twice Queue", "add_entries": []any{map[string]any{"item": "Abaddon's Gate"}}})
		if !slices.Equal(acctest.Strs(t, first["added"], "added"), []string{"Abaddon's Gate"}) || !slices.Equal(acctest.Strs(t, second["already_held"], "already_held"), []string{"Abaddon's Gate"}) {
			t.Errorf("adding twice: %v then %v", first, second)
		}
		if n := acctest.Num(t, second["entries"], "entries"); n != 3 {
			t.Errorf("entries = %d after the second add, want 3", n)
		}
		suite.Call(t, "playlist_edit", map[string]any{"playlist": "Zzyzx Twice Queue", "remove_entries": []any{map[string]any{"item": "Foundation"}}})
		again := suite.Call(t, "playlist_edit", map[string]any{"playlist": "Zzyzx Twice Queue", "remove_entries": []any{map[string]any{"item": "Foundation"}}})
		if !slices.Equal(acctest.Strs(t, again["not_held"], "not_held"), []string{"Foundation"}) {
			t.Errorf("the second removal: %v", again)
		}
		if n := len(acctest.Rows(t, suite.Call(t, "playlist_get", map[string]any{"playlist": "Zzyzx Twice Queue"})["entries"], "entries")); n != 2 {
			t.Errorf("the playlist holds %d entries, want 2", n)
		}
	})

	t.Run("a tag and a series added twice", func(t *testing.T) {
		t.Cleanup(func() {
			suite.Call(t, "item_edit", map[string]any{"library": "Fiction", "item": "Foundation", "remove_tags": []any{"zzyzx-twice"}, "remove_series": []any{"Zzyzx Twice Saga"}})
		})
		for i, want := range []bool{true, false} {
			out := suite.Call(t, "item_edit", map[string]any{"library": "Fiction", "item": "Foundation", "add_tags": []any{"zzyzx-twice"}, "add_series": []any{"Zzyzx Twice Saga #1"}})
			if updated := acctest.BoolOf(out["updated"]); updated != want {
				t.Errorf("call %d: updated = %v, want %v", i+1, updated, want)
			}
		}
		book := suite.Call(t, "item_get", map[string]any{"library": "Fiction", "item": "Foundation"})
		tags, series := acctest.Strs(t, book["tags"], "tags"), acctest.Strs(t, book["series"], "series")
		if countOf(tags, "zzyzx-twice") != 1 || countOf(series, "Zzyzx Twice Saga #1") != 1 {
			t.Errorf("tags %v, series %v: want each once", tags, series)
		}
		out := suite.Call(t, "item_edit", map[string]any{"library": "Fiction", "items": []any{"Foundation"}, "add_tags": []any{"zzyzx-twice"}})
		if n := acctest.Num(t, out["items_updated"], "items_updated"); n != 0 {
			t.Errorf("item_edit items add_tags of a held tag updated %d", n)
		}
	})

	t.Run("a rename done twice", func(t *testing.T) {
		t.Cleanup(func() {
			suite.Call(t, "metadata_rename", map[string]any{"field": "tags", "from": "zzyzx-space-opera", "to": "space-opera"})
		})
		first := suite.Call(t, "metadata_rename", map[string]any{"field": "tags", "from": "space-opera", "to": "zzyzx-space-opera"})
		if n := acctest.Num(t, first["items_updated"], "items_updated"); n != 2 {
			t.Errorf("first rename updated %d, want the 2 Expanse books", n)
		}
		second := suite.Call(t, "metadata_rename", map[string]any{"field": "tags", "from": "space-opera", "to": "zzyzx-space-opera"})
		if n := acctest.Num(t, second["items_updated"], "items_updated"); n != 0 {
			t.Errorf("second rename updated %d, want 0", n)
		}
		if tags := acctest.Strs(t, suite.Call(t, "server_tags", map[string]any{"kind": "tags"})["tags"], "tags"); slices.Contains(tags, "space-opera") || !slices.Contains(tags, "zzyzx-space-opera") {
			t.Errorf("tags after the renames = %v", tags)
		}
	})

	t.Run("a bookmark added twice", func(t *testing.T) {
		t.Cleanup(func() {
			suite.Call(t, "user_bookmark_edit", map[string]any{"library": "Fiction", "item": "Leviathan Wakes", "remove_bookmarks": []any{0.5}})
		})
		suite.Call(t, "user_bookmark_edit", map[string]any{"library": "Fiction", "item": "Leviathan Wakes", "add_bookmarks": []any{map[string]any{"time_s": 0.5, "title": "Zzyzx once"}}})
		suite.Call(t, "user_bookmark_edit", map[string]any{"library": "Fiction", "item": "Leviathan Wakes", "add_bookmarks": []any{map[string]any{"time_s": 0.5, "title": "Zzyzx twice"}}})
		marks := acctest.Rows(t, suite.Call(t, "user_bookmarks", map[string]any{"library": "Fiction", "item": "Leviathan Wakes"})["bookmarks"], "bookmarks")
		if len(marks) != 1 || marks[0]["title"] != "Zzyzx twice" {
			t.Errorf("bookmarks = %v, want one, renamed", marks)
		}
	})

	t.Run("a series merged twice", func(t *testing.T) {
		t.Cleanup(func() { restoreBook(t, "Foundation") })
		suite.Call(t, "item_edit", map[string]any{"library": "Fiction", "item": "Foundation", "add_series": []any{"Zzyzx Foundation Saga #1"}})
		suite.Call(t, "series_merge", map[string]any{"library": "Fiction", "from": "Zzyzx Foundation Saga", "into": "Foundation"})
		if msg := suite.CallErr(t, "series_merge", map[string]any{"library": "Fiction", "from": "Zzyzx Foundation Saga", "into": "Foundation"}); !strings.Contains(msg, "no series named") {
			t.Errorf("merging a series that is gone: %s", msg)
		}
	})
}

// countOf counts a value in a list.
func countOf(list []string, v string) int {
	n := 0
	for _, s := range list {
		if s == v {
			n++
		}
	}
	return n
}

// --- journey 9: resolve by id and by name, everywhere ------------------------

// Every list tool's rows are got again by id and by name, and both come back
// as the same record. A name two records share is refused with both ids,
// and a create under a taken name is refused rather than making a second.
func TestJourneyResolveByIDAndName(t *testing.T) {
	if !suite.Ready {
		t.Skip(suite.NotReady)
	}
	admin := adminClient(t)

	t.Run("libraries", func(t *testing.T) {
		for _, l := range acctest.Rows(t, suite.Call(t, "library_list", nil)["libraries"], "libraries") {
			byID, byName := suite.Call(t, "library_get", map[string]any{"library": l["id"]}), suite.Call(t, "library_get", map[string]any{"library": l["name"]})
			if byID["id"] != l["id"] || byName["id"] != l["id"] {
				t.Errorf("%v: by id %v, by name %v", l["name"], byID["id"], byName["id"])
			}
		}
	})

	t.Run("items", func(t *testing.T) {
		for _, lib := range []string{"Fiction", "Non-Fiction", "Messy"} {
			listed := acctest.Rows(t, suite.Call(t, "library_items", map[string]any{"library": lib, "limit": 100})["items"], "items")
			seen := map[string]int{}
			for _, it := range listed {
				seen[acctest.Str(it["title"])]++
			}
			for _, it := range listed {
				title := acctest.Str(it["title"])
				if byID := suite.Call(t, "item_get", map[string]any{"item": it["id"]}); byID["id"] != it["id"] {
					t.Errorf("%s by id = %v", title, byID["id"])
				}
				if seen[title] > 1 {
					if msg := suite.CallErr(t, "item_get", map[string]any{"library": lib, "item": title}); !strings.Contains(msg, acctest.Str(it["id"])) {
						t.Errorf("%s is two books; the refusal does not list %v: %s", title, it["id"], msg)
					}
					continue
				}
				if byName := suite.Call(t, "item_get", map[string]any{"library": lib, "item": title}); byName["id"] != it["id"] {
					t.Errorf("%s by title = %v, want %v", title, byName["id"], it["id"])
				}
			}
		}
	})

	t.Run("authors and series", func(t *testing.T) {
		for _, lib := range []string{"Fiction", "Messy"} {
			for _, a := range acctest.Rows(t, suite.Call(t, "author_list", map[string]any{"library": lib, "limit": 100})["authors"], "authors") {
				if got := suite.Call(t, "author_get", map[string]any{"author": a["id"]}); got["id"] != a["id"] {
					t.Errorf("author %v by id = %v", a["name"], got["id"])
				}
				if got := suite.Call(t, "author_get", map[string]any{"library": lib, "author": a["name"]}); got["id"] != a["id"] {
					t.Errorf("author %v by name = %v", a["name"], got["id"])
				}
			}
			for _, s := range acctest.Rows(t, suite.Call(t, "series_list", map[string]any{"library": lib, "limit": 100})["series"], "series") {
				if got := suite.Call(t, "series_get", map[string]any{"series": s["id"]}); got["id"] != s["id"] {
					t.Errorf("series %v by id = %v", s["name"], got["id"])
				}
				if got := suite.Call(t, "series_get", map[string]any{"library": lib, "series": s["name"]}); got["id"] != s["id"] {
					t.Errorf("series %v by name = %v", s["name"], got["id"])
				}
			}
		}
		// Isaac Asimov writes in two libraries: by name alone that is two
		// records, named
		if msg := suite.CallErr(t, "author_get", map[string]any{"author": "Isaac Asimov"}); !strings.Contains(msg, "pass an id") {
			t.Errorf("an author in two libraries: %s", msg)
		}
	})

	t.Run("a series renamed, found by the name it has now", func(t *testing.T) {
		// the server's filter data keeps a series under its old name for half
		// an hour after a rename; every lookup by name has to see the new one
		id := acctest.Str(suite.Call(t, "series_get", map[string]any{"library": "Fiction", "series": "Otherland"})["id"])
		t.Cleanup(func() { suite.Call(t, "series_edit", map[string]any{"series": id, "name": "Otherland"}) })

		suite.Call(t, "series_edit", map[string]any{"library": "Fiction", "series": "Otherland", "name": "Zzyzx Otherland"})
		if got := suite.Call(t, "series_get", map[string]any{"library": "Fiction", "series": "Zzyzx Otherland"}); got["id"] != id {
			t.Errorf("by the new name = %v, want %s", got["id"], id)
		}
		if msg := suite.CallErr(t, "series_get", map[string]any{"library": "Fiction", "series": "Otherland"}); !strings.Contains(msg, "no series named") {
			t.Errorf("the old name still resolves: %s", msg)
		}
		if total := acctest.Num(t, suite.Call(t, "library_items", map[string]any{"library": "Fiction", "filter": "series:Zzyzx Otherland"})["total"], "total"); total != 2 {
			t.Errorf("a filter by the new name finds %d books, want 2", total)
		}
		names := valuesIn(t, suite.Call(t, "library_filters", map[string]any{"library": "Fiction"})["series"], "series", "name")
		if !slices.Contains(names, "Zzyzx Otherland") || slices.Contains(names, "Otherland") {
			t.Errorf("library_filters series = %v, want the new name only", names)
		}
		// and renamed back by the name it has now
		suite.Call(t, "series_edit", map[string]any{"library": "Fiction", "series": "Zzyzx Otherland", "name": "Otherland"})
	})

	t.Run("users", func(t *testing.T) {
		for _, u := range acctest.Rows(t, suite.Call(t, "user_list", nil)["users"], "users") {
			if got := suite.Call(t, "user_get", map[string]any{"user": u["id"]}); got["id"] != u["id"] {
				t.Errorf("user %v by id = %v", u["username"], got["id"])
			}
			if got := suite.Call(t, "user_get", map[string]any{"user": u["username"]}); got["id"] != u["id"] {
				t.Errorf("user %v by name = %v", u["username"], got["id"])
			}
		}
	})

	t.Run("podcast episodes", func(t *testing.T) {
		for _, show := range podcasts {
			for _, e := range acctest.Rows(t, suite.Call(t, "podcast_episodes", map[string]any{"item": show})["episodes"], "episodes") {
				if got := suite.Call(t, "podcast_episode_get", map[string]any{"item": show, "episode": e["id"]}); got["id"] != e["id"] {
					t.Errorf("%s episode %v by id = %v", show, e["title"], got["id"])
				}
			}
		}
	})

	t.Run("collections sharing a name", func(t *testing.T) {
		made := suite.Call(t, "collection_create", map[string]any{"library": "Fiction", "name": "Zzyzx Shared", "items": []any{"Foundation"}})
		madeID := acctest.Str(made["id"])
		t.Cleanup(func() {
			eventually(t, "deleting a collection", func() error {
				_, err := admin.CollectionDelete(context.WithoutCancel(ctx), abs.CollectionID(madeID))
				return err
			})
		})

		if msg := suite.CallErr(t, "collection_create", map[string]any{"library": "Fiction", "name": "zzyzx shared", "items": []any{"Second Foundation"}}); !strings.Contains(msg, madeID) {
			t.Errorf("a create under a taken name: %s", msg)
		}
		// the server itself makes a second happily; with two, a name is refused
		shared, err := client.Record(admin.CollectionCreate(ctx, abs.CollectionCreateRequest{LibraryId: abs.LibraryID(libraryID(t, "Fiction")), Name: "Zzyzx Shared", Books: []string{itemID(t, "Fiction", "Second Foundation")}}))
		if err != nil {
			t.Fatal(err)
		}
		twin := string(shared.Id)
		t.Cleanup(func() {
			eventually(t, "deleting a collection", func() error { _, err := admin.CollectionDelete(context.WithoutCancel(ctx), shared.Id); return err })
		})
		msg := suite.CallErr(t, "collection_get", map[string]any{"collection": "Zzyzx Shared"})
		if !strings.Contains(msg, madeID) || !strings.Contains(msg, twin) {
			t.Errorf("a name two collections share: %s", msg)
		}
		if msg := suite.CallErr(t, "collection_edit", map[string]any{"collection": "Zzyzx Shared", "add_items": []any{"Leviathan Wakes"}}); !strings.Contains(msg, "pass an id") {
			t.Errorf("an edit by a shared name: %s", msg)
		}
		for _, id := range []string{madeID, twin} {
			if got := suite.Call(t, "collection_get", map[string]any{"collection": id}); got["id"] != id {
				t.Errorf("collection by id %s = %v", id, got["id"])
			}
		}
	})

	t.Run("a collection renamed, found by the name it has now", func(t *testing.T) {
		made := acctest.Str(suite.Call(t, "collection_create", map[string]any{"library": "Fiction", "name": "Zzyzx Renamed Shelf", "items": []any{"Foundation"}})["id"])
		other := acctest.Str(suite.Call(t, "collection_create", map[string]any{"library": "Fiction", "name": "Zzyzx Other Shelf", "items": []any{"Second Foundation"}})["id"])
		t.Cleanup(func() {
			for _, id := range []string{made, other} {
				eventually(t, "deleting a collection", func() error {
					_, err := admin.CollectionDelete(context.WithoutCancel(ctx), abs.CollectionID(id))
					return err
				})
			}
		})

		if msg := suite.CallErr(t, "collection_edit", map[string]any{"collection": other, "name": "zzyzx renamed shelf"}); !strings.Contains(msg, made) {
			t.Errorf("renaming onto a taken name: %s", msg)
		}
		suite.Call(t, "collection_edit", map[string]any{"collection": "Zzyzx Renamed Shelf", "name": "Zzyzx Shelf Anew"})
		if got := suite.Call(t, "collection_get", map[string]any{"collection": "Zzyzx Shelf Anew"}); got["id"] != made {
			t.Errorf("by the new name = %v, want %s", got["id"], made)
		}
		if msg := suite.CallErr(t, "collection_get", map[string]any{"collection": "Zzyzx Renamed Shelf"}); !strings.Contains(msg, "no collection named") {
			t.Errorf("the old name still resolves: %s", msg)
		}
		// renamed to the name it already has, in another case, is not a clash with itself
		suite.Call(t, "collection_edit", map[string]any{"collection": made, "name": "ZZYZX SHELF ANEW"})
	})

	t.Run("playlists sharing a name", func(t *testing.T) {
		made := suite.Call(t, "playlist_create", map[string]any{"library": "Fiction", "name": "Zzyzx Shared List", "entries": []any{map[string]any{"item": "Foundation"}}})
		madeID := acctest.Str(made["id"])
		t.Cleanup(func() {
			eventually(t, "deleting a playlist", func() error {
				_, err := admin.PlaylistDelete(context.WithoutCancel(ctx), abs.PlaylistID(madeID))
				return err
			})
		})

		if msg := suite.CallErr(t, "playlist_create", map[string]any{"library": "Fiction", "name": "Zzyzx Shared List"}); !strings.Contains(msg, madeID) {
			t.Errorf("a create under a taken name: %s", msg)
		}
		shared, err := client.Record(admin.PlaylistCreate(ctx, abs.PlaylistCreateRequest{LibraryId: abs.LibraryID(libraryID(t, "Fiction")), Name: "Zzyzx Shared List", Items: []abs.PlaylistEntry{{LibraryItemId: abs.LibraryItemID(itemID(t, "Fiction", "Second Foundation"))}}}))
		if err != nil {
			t.Fatal(err)
		}
		twin := string(shared.Id)
		t.Cleanup(func() {
			eventually(t, "deleting a playlist", func() error { _, err := admin.PlaylistDelete(context.WithoutCancel(ctx), shared.Id); return err })
		})
		msg := suite.CallErr(t, "playlist_get", map[string]any{"playlist": "Zzyzx Shared List"})
		if !strings.Contains(msg, madeID) || !strings.Contains(msg, twin) {
			t.Errorf("a name two playlists share: %s", msg)
		}
		if msg := suite.CallErr(t, "playlist_edit", map[string]any{"playlist": twin, "name": "Zzyzx Shared List"}); !strings.Contains(msg, madeID) {
			t.Errorf("renaming onto a taken name: %s", msg)
		}
	})

	t.Run("libraries sharing a name", func(t *testing.T) {
		// Audiobookshelf takes a second library by an existing name too
		original := libraryID(t, "Podcasts")
		made, err := client.Record(admin.LibraryCreate(ctx, abs.LibraryCreateRequest{Name: "Podcasts", MediaType: "book", Folders: []abs.LibraryFolder{{FullPath: "/scratch"}}}))
		if err != nil {
			t.Fatal(err)
		}
		twin := string(made.Id)
		t.Cleanup(func() {
			eventually(t, "deleting the twin library", func() error { _, err := admin.LibraryDelete(context.WithoutCancel(ctx), made.Id); return err })
		})
		msg := suite.CallErr(t, "library_get", map[string]any{"library": "podcasts"})
		if !strings.Contains(msg, twin) || !strings.Contains(msg, original) {
			t.Errorf("a name two libraries share: %s", msg)
		}
		if got := suite.Call(t, "library_get", map[string]any{"library": twin}); got["id"] != twin {
			t.Errorf("the twin by id = %v", got["id"])
		}
		if msg := suite.CallErr(t, "library_create", map[string]any{"name": "Fiction", "folders": []any{"/scratch"}}); !strings.Contains(msg, "already exists") {
			t.Errorf("a create under a taken name: %s", msg)
		}
	})
}
