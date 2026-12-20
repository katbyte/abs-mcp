//go:build acceptance

// The tools that reach a metadata provider. Audiobookshelf, not abs-mcp, makes
// these calls, so they are intercepted at its edge by go-kt's record/replay
// proxy (test/replayproxy): by default they replay from testdata/cassettes
// and touch no network, and `make record` refreshes them
// against the real Audible, Audnexus and iTunes.
//
// The multi-step flows are ordered subtests rather than separate tests,
// because the second step needs an asin or a feed url the first one returns -
// which is also how a real curation session runs.
package tools_test

import (
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/katbyte/abs-mcp/acceptance/internal/podcastfeed"
	"github.com/katbyte/go-kt/mcp/acctest"
)

// requireProviders skips when the proxy is not up, so these fail for a real
// reason rather than a confusing connection error.
func requireProviders(t *testing.T) {
	t.Helper()

	if !suite.Ready {
		t.Skip(suite.NotReady)
	}
	if !providersReady() {
		t.Skip("the provider proxy is not running")
	}
}

// restoreBook puts a seeded book's metadata back after a test has matched over
// it, so the rest of the suite still sees the fixture it expects.
func restoreBook(t *testing.T, title string) {
	t.Helper()

	for i, b := range books {
		if b.Title != title {
			continue
		}
		// a match leaves an asin and fills empty fields, and the fixture had
		// none of those: an asin left behind makes the book matched for every
		// test after this one
		args := map[string]any{
			"item": title, "title": b.Title, "authors": []any{b.Author},
			"narrators": []any{b.Narrator}, "publisher": b.Publisher,
			"year": b.Year, "language": b.Language,
			"tags": toAny(b.Tags), "genres": toAny(b.Genres),
			"clear": []any{"asin", "isbn", "subtitle", "description"},
		}
		if len(b.Series) > 0 {
			args["series"] = toAny(b.Series)
		}
		suite.Call(t, "item_edit", args)

		// a match fetches the store's cover too: fiction's fixtures have
		// none, and non-fiction's is the cover.jpg in the book's folder
		got := suite.Call(t, "item_get", map[string]any{"item": title})
		switch fiction := i < libraries[0].Items; {
		case fiction && got["no_cover"] == nil:
			suite.Call(t, "item_cover_edit", map[string]any{"item": title, "remove": true})
		case !fiction:
			if folder := acctest.Str(got["full_path"]); folder != "" {
				suite.Call(t, "item_cover_edit", map[string]any{"item": title, "file": folder + "/cover.jpg"})
			}
		}

		return
	}
	t.Fatalf("no fixture named %q to restore", title)
}

// item_match asks a provider for candidates and changes nothing;
// item_match_apply then pulls one in.
func TestItemMatchAndApply(t *testing.T) {
	requireProviders(t)

	const book = "Second Foundation"
	var asin string

	t.Run("item_match", func(t *testing.T) {
		out := suite.Call(t, "item_match", map[string]any{
			"item": book, "providers": []any{"audible"}, "title": "Second Foundation", "author": "Isaac Asimov",
		})
		if out["provider"] != "audible" {
			t.Errorf("provider = %v, want audible", out["provider"])
		}

		candidates := acctest.Rows(t, out["candidates"], "candidates")
		if len(candidates) == 0 {
			t.Fatal("audible returned no candidates for Second Foundation")
		}
		// a real catalogue entry, not just a well-formed empty shell
		first := candidates[0]
		title := acctest.Str(first["title"])
		if !strings.Contains(strings.ToLower(title), "foundation") {
			t.Errorf("first candidate title = %q, want it to mention Foundation", title)
		}
		if idx := acctest.Num(t, first["index"], "index"); idx != 0 {
			t.Errorf("first candidate index = %d, want 0", idx)
		}
		asin = acctest.Str(first["asin"])
		if asin == "" {
			t.Error("no asin on the first candidate; item_match_apply has nothing to match on")
		}

		// nothing may have changed yet: these are suggestions
		if item := suite.Call(t, "item_get", map[string]any{"item": book}); item["asin"] != nil {
			t.Errorf("item_match set an asin (%v); it must only suggest", item["asin"])
		}
	})

	t.Run("item_match_apply needs a candidate", func(t *testing.T) {
		msg := suite.CallErr(t, "item_match_apply", map[string]any{"confirm": true, "item": book, "providers": []any{"audible"}, "override_details": true})
		if !strings.Contains(msg, "candidate") {
			t.Errorf("a match naming no candidate, asin or isbn was not refused: %s", msg)
		}
	})

	t.Run("item_match_apply", func(t *testing.T) {
		if asin == "" {
			t.Skip("item_match produced no asin")
		}
		t.Cleanup(func() { restoreBook(t, book) })

		out := suite.Call(t, "item_match_apply", map[string]any{
			"confirm": true,
			"item":    book, "providers": []any{"audible"}, "asin": asin, "override_details": true,
		})
		if updated := acctest.BoolOf(out["updated"]); !updated {
			t.Errorf("item_match_apply reported no update: %v", out)
		}

		item := suite.Call(t, "item_get", map[string]any{"item": book})
		if got := acctest.Str(item["asin"]); got != asin {
			t.Errorf("asin = %q, want the matched %q", got, asin)
		}
	})

	// the batch form takes the same asin as an explicit pair, and records the
	// store it came from on the book
	t.Run("item_match_apply_batch", func(t *testing.T) {
		if asin == "" {
			t.Skip("item_match produced no asin")
		}
		t.Cleanup(func() { restoreBook(t, book) })

		if msg := suite.CallErr(t, "item_match_apply_batch", map[string]any{"confirm": true, "providers": []any{"audible"}}); msg == "" {
			t.Error("a batch with no matches should be refused")
		}

		out := suite.Call(t, "item_match_apply_batch", map[string]any{
			"confirm": true,
			"matches": []any{map[string]any{"item": book, "asin": asin}}, "providers": []any{"audible"}, "override_details": true,
		})
		if applied := acctest.Num(t, out["applied"], "applied"); applied != 1 {
			t.Errorf("applied = %d, want 1: %v", applied, out)
		}
		results := acctest.Rows(t, out["results"], "results")
		if len(results) != 1 {
			t.Fatalf("results = %v, want one row", results)
		}
		if updated := acctest.BoolOf(results[0]["updated"]); !updated {
			t.Errorf("the row reports no update: %v", results[0])
		}
		if msg := acctest.Str(results[0]["error"]); msg != "" {
			t.Errorf("the row failed: %s", msg)
		}

		item := suite.Call(t, "item_get", map[string]any{"item": book})
		if got := acctest.Str(item["asin"]); got != asin {
			t.Errorf("asin = %q, want %q", got, asin)
		}
		if tags := acctest.Strs(t, item["tags"], "tags"); !slices.Contains(tags, "zz-provider:audible") {
			t.Errorf("tags = %v, want the store recorded as zz-provider:audible", tags)
		}

		// item_match_tag backfills that tag: a book that already carries it
		// is counted and left alone, and overwrite looks the asin up again
		t.Run("item_match_tag", func(t *testing.T) {
			out := suite.Call(t, "item_match_tag", map[string]any{"library": "Fiction", "providers": []any{"audible"}})
			if already := acctest.Num(t, out["already_tagged"], "already_tagged"); already != 1 {
				t.Errorf("already_tagged = %d, want the one matched book: %v", already, out)
			}
			if tagged := acctest.Num(t, out["tagged"], "tagged"); tagged != 0 {
				t.Errorf("tagged = %d, want 0 without overwrite", tagged)
			}

			out = suite.Call(t, "item_match_tag", map[string]any{"library": "Fiction", "providers": []any{"audible"}, "overwrite": true})
			if tagged := acctest.Num(t, out["tagged"], "tagged"); tagged != 1 {
				t.Errorf("tagged = %d, want 1 with overwrite: %v", tagged, out)
			}
			tagRows := acctest.Rows(t, out["rows"], "rows")
			if len(tagRows) != 1 {
				t.Fatalf("rows = %v, want the one book", tagRows)
			}
			if provider := acctest.Str(tagRows[0]["provider"]); provider != "audible" {
				t.Errorf("provider = %q, want audible, the store that has the asin", provider)
			}
		})
	})
}

// item_cover_search returns urls; item_cover_edit has the server fetch one.
func TestItemCoverSearchAndSet(t *testing.T) {
	requireProviders(t)

	const book = "Foundation and Empire"
	var coverURL string

	t.Run("item_cover_search", func(t *testing.T) {
		out := suite.Call(t, "item_cover_search", map[string]any{
			"item": book, "providers": []any{"audible"},
			"title": "Foundation and Empire", "author": "Isaac Asimov",
		})
		if out["item"] != book {
			t.Errorf("item = %v", out["item"])
		}

		covers := acctest.Strs(t, out["covers"], "covers")
		if len(covers) == 0 {
			t.Fatal("no cover candidates returned")
		}
		if !strings.HasPrefix(covers[0], "http") {
			t.Errorf("cover = %q, want a url", covers[0])
		}
		coverURL = covers[0]
	})

	t.Run("item_cover_edit", func(t *testing.T) {
		if coverURL == "" {
			t.Skip("item_cover_search produced no url")
		}
		t.Cleanup(func() { suite.Call(t, "item_cover_edit", map[string]any{"item": book, "remove": true}) })

		out := suite.Call(t, "item_cover_edit", map[string]any{"item": book, "url": coverURL})
		if cover := acctest.Str(out["cover"]); cover == "" {
			t.Errorf("item_cover_edit cover = %v, want the one it set, read back", out["cover"])
		}

		// the fixtures start with no cover, so this is visible on the item
		if item := suite.Call(t, "item_get", map[string]any{"item": book}); item["no_cover"] != nil {
			t.Errorf("no_cover = %v, want the cover to have been set", item["no_cover"])
		}
	})
}

// the from_asin path pulls Audible's chapter list, as opposed to the explicit
// list covered in item_test.go. The fixture is a one-second file, so the
// store's chapters for the real Foundation - hours of them - are another
// recording's: they are refused, and the book keeps the chapters it had.
// journey_chapters_test.go sets a store's list that fits.
func TestItemChaptersSetFromASIN(t *testing.T) {
	requireProviders(t)

	const book = "Foundation"

	match := suite.Call(t, "item_match", map[string]any{
		"item": book, "providers": []any{"audible"}, "title": "Foundation", "author": "Isaac Asimov",
	})
	candidates := acctest.Rows(t, match["candidates"], "candidates")
	if len(candidates) == 0 {
		t.Skip("no audible candidate to take an asin from")
	}
	asin := acctest.Str(candidates[0]["asin"])
	if asin == "" {
		t.Skip("no asin on the candidate")
	}

	before := suite.Call(t, "item_get", map[string]any{"item": book, "chapters": true})["chapter_list"]
	msg := suite.CallErr(t, "item_chapters_set", map[string]any{"item": book, "from_asin": asin, "region": "us"})
	if !strings.Contains(msg, "another recording") || !strings.Contains(msg, asin) {
		t.Errorf("a recording's chapters past the end of the audio: %s", msg)
	}
	if after := suite.Call(t, "item_get", map[string]any{"item": book, "chapters": true})["chapter_list"]; !sameJSON(before, after) {
		t.Errorf("the refused chapters were written: %v, was %v", after, before)
	}
}

// author_match looks the name up and author_match_apply takes the asin it
// found: two calls, with the candidate in between for a decision.
func TestAuthorMatchAndApply(t *testing.T) {
	requireProviders(t)

	t.Cleanup(func() {
		suite.Call(t, "author_edit", map[string]any{
			"library": "Fiction", "author": "Isaac Asimov", "clear": []any{"description", "asin", "image"},
		})
	})

	out := suite.Call(t, "author_match", map[string]any{
		"library": "Fiction", "author": "Isaac Asimov", "query": "Isaac Asimov",
	})
	cand, ok := out["candidate"].(map[string]any)
	if !ok {
		t.Fatalf("candidate = %T, want who Audible has for Isaac Asimov", out["candidate"])
	}
	if name := acctest.Str(cand["name"]); name != "Isaac Asimov" {
		t.Errorf("candidate name = %q", name)
	}
	if matches := acctest.BoolOf(cand["name_matches"]); !matches {
		t.Errorf("the author's own name was not flagged as matching: %v", cand)
	}
	asin := acctest.Str(cand["asin"])
	if asin == "" {
		t.Fatal("candidate has no asin")
	}
	// nothing applied by the lookup
	if got := suite.Call(t, "author_get", map[string]any{"library": "Fiction", "author": "Isaac Asimov"}); got["asin"] != nil && got["asin"] != "" {
		t.Errorf("author_match changed the record: asin = %v", got["asin"])
	}

	out = suite.Call(t, "author_match_apply", map[string]any{
		"library": "Fiction", "author": "Isaac Asimov", "asin": asin, "region": "us",
	})
	if updated := acctest.BoolOf(out["updated"]); !updated {
		t.Errorf("author_match_apply reported no update: %v", out)
	}
	author, ok := out["author"].(map[string]any)
	if !ok {
		t.Fatalf("author = %T", out["author"])
	}
	if got := acctest.Str(author["asin"]); got != asin {
		t.Errorf("asin = %q, want %s", got, asin)
	}
	if desc := acctest.Str(author["description"]); desc == "" {
		t.Error("author_match_apply set no description")
	}
}

// The provider's name lookup is tolerant, so it can return someone else. The
// candidate says so through name_matches, and applying it is still a choice.
func TestAuthorMatchFlagsADifferentName(t *testing.T) {
	requireProviders(t)

	t.Cleanup(func() {
		suite.Call(t, "author_edit", map[string]any{
			"library": "Fiction", "author": "Tad Williams", "clear": []any{"description", "asin", "image"},
		})
	})

	// a query that finds a real author who is not this one
	out := suite.Call(t, "author_match", map[string]any{
		"library": "Fiction", "author": "Tad Williams", "query": "Isaac Asimov",
	})
	cand, ok := out["candidate"].(map[string]any)
	if !ok {
		t.Fatalf("candidate = %T, want the author Audible found", out["candidate"])
	}
	if name := acctest.Str(cand["name"]); name != "Isaac Asimov" {
		t.Errorf("candidate name = %q", name)
	}
	if matches := acctest.BoolOf(cand["name_matches"]); matches {
		t.Errorf("Isaac Asimov was flagged as Tad Williams's own name: %v", cand)
	}
	asin := acctest.Str(cand["asin"])
	if asin == "" {
		t.Fatal("candidate has no asin to apply")
	}

	// the asin applies whoever it names, on purpose
	out = suite.Call(t, "author_match_apply", map[string]any{
		"library": "Fiction", "author": "Tad Williams", "asin": asin,
	})
	if updated := acctest.BoolOf(out["updated"]); !updated {
		t.Errorf("applying by asin reported no update: %v", out)
	}
	author := object(out["author"])
	if got := acctest.Str(author["asin"]); got != asin {
		t.Errorf("asin after apply = %q, want %s", got, asin)
	}
}

// author_edit image_url hands the server a url to download.
func TestAuthorEditImage(t *testing.T) {
	requireProviders(t)

	// a cover url is a real image the proxy already has to serve; reusing one
	// keeps this test from depending on a second provider
	covers := acctest.Strs(t, suite.Call(t, "item_cover_search", map[string]any{
		"item": "Leviathan Wakes", "providers": []any{"audible"},
		"title": "Leviathan Wakes", "author": "James S. A. Corey",
	})["covers"], "covers")
	if len(covers) == 0 {
		t.Skip("no image url available to set")
	}

	// the fixture's authors have no photo, which audit_authors counts
	t.Cleanup(func() {
		suite.Call(t, "author_edit", map[string]any{"library": "Fiction", "author": "James S. A. Corey", "clear": []any{"image"}})
	})
	out := suite.Call(t, "author_edit", map[string]any{
		"library": "Fiction", "author": "James S. A. Corey", "image_url": covers[0],
	})
	author, ok := out["author"].(map[string]any)
	if !ok {
		t.Fatalf("author = %T", out["author"])
	}
	if name := acctest.Str(author["name"]); name != "James S. A. Corey" {
		t.Errorf("name = %q", name)
	}
	if img := acctest.BoolOf(author["has_image"]); !img {
		t.Errorf("has_image = %v, want the downloaded image to be reported: %v", author["has_image"], author)
	}
	// and read back, not only the answer's word for it
	if got := suite.Call(t, "author_get", map[string]any{"library": "Fiction", "author": "James S. A. Corey"}); !acctest.BoolOf(got["has_image"]) {
		t.Errorf("author_get has_image = %v after the photo was set", got["has_image"])
	}
}

func TestAuthorEditImageValidation(t *testing.T) {
	requireProviders(t)

	if msg := suite.CallErr(t, "author_edit", map[string]any{
		"library": "Fiction", "author": "Isaac Asimov", "image_url": "  ",
	}); !strings.Contains(msg, "nothing to change") {
		t.Errorf("a blank url: %s", msg)
	}
	if msg := suite.CallErr(t, "author_edit", map[string]any{
		"library": "Fiction", "author": "Isaac Asimov", "image_url": "https://img.zzyzx.test/a.jpg", "clear": []any{"image"},
	}); !strings.Contains(msg, "one or the other") {
		t.Errorf("a photo set and cleared in one call: %s", msg)
	}
}

// the whole podcast flow: find one on iTunes, subscribe, read its feed, change
// its download settings, and queue an episode.
//
// Every step after the subscribe addresses the podcast by the id podcast_add
// returned, not by title: the folder name we pass does not become the title,
// which comes from the feed. The show is a made-up one the proxy serves.
func TestPodcastProviderFlow(t *testing.T) {
	requireProviders(t)

	const show = podcastfeed.Title
	var feedURL, podcastID string

	t.Run("podcast_search", func(t *testing.T) {
		out := suite.Call(t, "podcast_search", map[string]any{"query": show, "limit": 5})

		results := acctest.Rows(t, out["results"], "results")
		if len(results) == 0 {
			t.Fatalf("iTunes returned nothing for %q", show)
		}
		for _, r := range results {
			if u := acctest.Str(r["feed_url"]); strings.HasPrefix(u, "http") {
				feedURL = u
				break
			}
		}
		if feedURL == "" {
			t.Fatalf("no feed url among the results: %v", results)
		}
	})

	t.Run("podcast_add", func(t *testing.T) {
		if feedURL == "" {
			t.Skip("podcast_search produced no feed url")
		}

		out := suite.Call(t, "podcast_add", map[string]any{
			"feed_url": feedURL, "library": "Podcasts", "folder": "Provider Test Podcast",
			"auto_download": false,
		})
		podcastID = acctest.Str(out["id"])
		if podcastID == "" {
			t.Fatalf("podcast_add returned no id: %v", out)
		}
		if episodes := acctest.Num(t, out["feed_episodes"], "feed_episodes"); episodes == 0 {
			t.Error("the feed reported no episodes")
		}
		if title := acctest.Str(out["title"]); title == "" {
			t.Error("the new podcast has no title")
		}
	})

	// registered after podcast_add's subtest so it runs once the flow is done,
	// keeping the Podcasts library at the two shows the rest of the suite counts on
	t.Cleanup(func() {
		if podcastID != "" {
			suite.Call(t, "item_delete", map[string]any{"confirm": true, "item": podcastID, "delete_files": true})
		}
	})

	t.Run("podcast_feed_episodes", func(t *testing.T) {
		if podcastID == "" {
			t.Skip("nothing subscribed")
		}
		out := suite.Call(t, "podcast_feed_episodes", map[string]any{"item": podcastID, "limit": 5})

		episodes := acctest.Rows(t, out["episodes"], "episodes")
		if len(episodes) == 0 {
			t.Fatal("the feed listed no episodes")
		}
		if title := acctest.Str(episodes[0]["title"]); title == "" {
			t.Error("the first feed episode has no title")
		}
		if total := acctest.Num(t, out["total"], "total"); total == 0 {
			t.Error("total = 0")
		}
	})

	t.Run("podcast_edit", func(t *testing.T) {
		if podcastID == "" {
			t.Skip("nothing subscribed")
		}
		out := suite.Call(t, "podcast_edit", map[string]any{
			"item": podcastID, "auto_download": true,
			"schedule": "0 * * * *", "keep_episodes": 3, "new_per_check": 1,
		})
		// the settings as the server now has them, not as they were asked
		if !acctest.BoolOf(out["auto_download"]) || out["schedule"] != "0 * * * *" || acctest.Num(t, out["keep_episodes"], "keep_episodes") != 3 || acctest.Num(t, out["new_per_check"], "new_per_check") != 1 {
			t.Errorf("podcast_edit = %v, want the settings read back", out)
		}
	})

	t.Run("podcast_episode_download", func(t *testing.T) {
		if podcastID == "" {
			t.Skip("nothing subscribed")
		}
		// the download runs in the background; the tool returns once queued,
		// which is what is asserted here
		out := suite.Call(t, "podcast_episode_download", map[string]any{
			"item": podcastID, "indexes": []any{0},
		})
		if queued := acctest.Strs(t, out["queued"], "queued"); len(queued) != 1 {
			t.Errorf("queued = %v, want one episode", queued)
		}
	})

	t.Run("podcast_check_new", func(t *testing.T) {
		if podcastID == "" {
			t.Skip("nothing subscribed")
		}
		out := suite.Call(t, "podcast_check_new", map[string]any{"item": podcastID, "limit": 1})
		if out["podcast"] == nil {
			t.Errorf("podcast_check_new returned no podcast: %v", out)
		}
		// queued may legitimately be empty when the episode is already held
		acctest.Rows(t, out["queued"], "queued")
	})
}

// The stores are asked in the order given, and the first with anything
// answers. The Canadian store is served here with nothing to sell, so the US
// store's answer is what comes back, and says it is the US store's; asked the
// other way round, the Canadian store is not asked at all.
func TestProvidersAreAskedInOrder(t *testing.T) {
	requireProviders(t)

	var mu sync.Mutex
	asked := 0
	t.Cleanup(proxy.Serve("api.audible.ca", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		asked++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"products":[],"total_results":0}`)
	})))
	canadaAsked := func() int {
		mu.Lock()
		defer mu.Unlock()
		return asked
	}
	book := map[string]any{"item": "Second Foundation", "title": "Second Foundation", "author": "Isaac Asimov"}

	out := suite.Call(t, "item_match", withArgs(book, map[string]any{"providers": []any{"audible.ca", "audible"}}))
	if out["provider"] != "audible" || len(acctest.Rows(t, out["candidates"], "candidates")) == 0 || canadaAsked() == 0 {
		t.Errorf("item_match, the Canadian store first: provider %v, %d candidates, the Canadian store asked %d times", out["provider"], len(acctest.Rows(t, out["candidates"], "candidates")), canadaAsked())
	}
	// the store with nothing, alone: an answer with no candidates, naming it
	if out = suite.Call(t, "item_match", withArgs(book, map[string]any{"providers": []any{"audible.ca"}})); out["provider"] != "audible.ca" || len(acctest.Rows(t, out["candidates"], "candidates")) != 0 {
		t.Errorf("item_match at the Canadian store alone = %v", out)
	}

	before := canadaAsked()
	out = suite.Call(t, "item_match", withArgs(book, map[string]any{"providers": []any{"audible", "audible.ca"}}))
	if out["provider"] != "audible" || canadaAsked() != before {
		t.Errorf("item_match, the US store first: provider %v, and the Canadian store was asked %d more times", out["provider"], canadaAsked()-before)
	}

	covers := suite.Call(t, "item_cover_search", map[string]any{
		"item": "Foundation and Empire", "title": "Foundation and Empire", "author": "Isaac Asimov", "providers": []any{"audible.ca", "audible"},
	})
	if covers["provider"] != "audible" || len(acctest.Strs(t, covers["covers"], "covers")) == 0 || canadaAsked() == before {
		t.Errorf("item_cover_search, the Canadian store first = %v", covers)
	}
}
