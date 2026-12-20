//go:build acceptance

package tools_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/katbyte/abs-mcp/sdk/abs"
	"github.com/katbyte/go-kt/mcp/acctest"
	"github.com/katbyte/go-kt/pointer"
	"github.com/katbyte/pandorest/client"
)

func TestItemGet(t *testing.T) {
	// name resolution: the title alone must find it, apostrophe and all
	for _, tc := range []struct{ title, year, author, narrator string }{
		{"Foundation", "1951", "Isaac Asimov", "Scott Brick"},
		{"Abaddon's Gate", "2013", "James S. A. Corey", "Jefferson Mays"},
	} {
		item := suite.Call(t, "item_get", map[string]any{"item": tc.title})
		if item["title"] != tc.title {
			t.Errorf("title = %v, want %v", item["title"], tc.title)
		}
		if item["year"] != tc.year {
			t.Errorf("%s year = %v, want %s", tc.title, item["year"], tc.year)
		}
		if item["author"] != tc.author {
			t.Errorf("%s author = %v, want %s", tc.title, item["author"], tc.author)
		}
		if item["narrator"] != tc.narrator {
			t.Errorf("%s narrator = %v, want %s", tc.title, item["narrator"], tc.narrator)
		}
		if item["type"] != "book" {
			t.Errorf("%s type = %v, want book", tc.title, item["type"])
		}
		if noCover := acctest.BoolOf(item["no_cover"]); !noCover {
			t.Errorf("%s should report no_cover", tc.title)
		}
	}

	// the series projection is "Name #sequence"
	item := suite.Call(t, "item_get", map[string]any{"item": "Sea of Silver Light"})
	if series := acctest.Strs(t, item["series"], "series"); !slices.Equal(series, []string{"Otherland #4"}) {
		t.Errorf("series = %v, want [Otherland #4]", series)
	}

	// non-fiction has no series at all
	if item := suite.Call(t, "item_get", map[string]any{"item": "War Is a Racket"}); item["series"] != nil {
		t.Errorf("War Is a Racket has series %v, want none", item["series"])
	}
}

func TestItemGetUnknown(t *testing.T) {
	if msg := suite.CallErr(t, "item_get", map[string]any{"item": "No Such Book"}); msg == "" {
		t.Error("an unknown title should be an error")
	}
}

// files are off by default and pulled in on request, because a real item's
// track list is unbounded.
func TestItemGetFiles(t *testing.T) {
	if bare := suite.Call(t, "item_get", map[string]any{"item": "Foundation"}); bare["track_list"] != nil {
		t.Errorf("track_list = %v, want none unless asked for", bare["track_list"])
	}

	out := suite.Call(t, "item_get", map[string]any{"item": "Foundation", "files": true})

	if out["title"] != "Foundation" {
		t.Errorf("title = %v", out["title"])
	}
	tracks := acctest.Rows(t, out["track_list"], "track_list")
	if len(tracks) != 1 {
		t.Fatalf("tracks = %d, want the single fixture file", len(tracks))
	}
	if name := acctest.Str(tracks[0]["filename"]); name != "01.mp3" {
		t.Errorf("filename = %v, want 01.mp3", tracks[0]["filename"])
	}
	// ffprobe ran on it, so the codec must have come back
	if codec := acctest.Str(tracks[0]["codec"]); codec == "" {
		t.Errorf("no codec probed: %v", tracks[0])
	}
	if acctest.Num(t, tracks[0]["duration_s"], "duration_s") != 1 || acctest.Num(t, tracks[0]["size"], "size") <= 0 {
		t.Errorf("track = %v, want one second and its size in bytes", tracks[0])
	}
}

// the fixtures are one-second files with no embedded chapters.
func TestItemGetChapters(t *testing.T) {
	if bare := suite.Call(t, "item_get", map[string]any{"item": "Foundation"}); bare["chapter_list"] != nil {
		t.Errorf("chapter_list = %v, want none unless asked for", bare["chapter_list"])
	}

	out := suite.Call(t, "item_get", map[string]any{"item": "Foundation", "chapters": true})

	if out["title"] != "Foundation" {
		t.Errorf("title = %v", out["title"])
	}
	if chapters := acctest.Rows(t, out["chapter_list"], "chapter_list"); len(chapters) != 0 {
		t.Errorf("chapter_list = %v, want none on the fixtures", chapters)
	}
}

// item_chapters_set has two modes; the explicit list needs no provider.
func TestItemChaptersSetExplicit(t *testing.T) {
	out := suite.Call(t, "item_chapters_set", map[string]any{
		"item": "War Is a Racket",
		"chapters": []any{
			map[string]any{"title": "Chapter One", "start_s": 0},
			map[string]any{"title": "Chapter Two", "start_s": 0.5},
		},
	})
	if n := acctest.Num(t, out["chapters"], "chapters"); n != 2 {
		t.Errorf("chapters = %d, want 2", n)
	}
	t.Cleanup(func() {
		suite.Call(t, "item_chapters_set", map[string]any{
			"item":     "War Is a Racket",
			"chapters": []any{map[string]any{"title": "Chapter One", "start_s": 0}},
		})
	})

	got := suite.Call(t, "item_get", map[string]any{"item": "War Is a Racket", "chapters": true})
	chapters := acctest.Rows(t, got["chapter_list"], "chapter_list")
	if len(chapters) != 2 {
		t.Fatalf("read back %d chapters, want 2", len(chapters))
	}
	if chapters[0]["title"] != "Chapter One" {
		t.Errorf("chapter 1 title = %v", chapters[0]["title"])
	}
}

func TestItemEditRoundTrip(t *testing.T) {
	out := suite.Call(t, "item_edit", map[string]any{
		"item": "War Is a Racket", "subtitle": "The Antiwar Classic",
		"tags": []any{"war", "politics", "acceptance-test"},
	})
	if updated := acctest.BoolOf(out["updated"]); !updated {
		t.Errorf("item_edit reported no update: %v", out)
	}
	if fields := acctest.Strs(t, out["fields_sent"], "fields_sent"); !slices.Contains(fields, "subtitle") {
		t.Errorf("fields_sent = %v, want subtitle among them", fields)
	}
	t.Cleanup(func() {
		suite.Call(t, "item_edit", map[string]any{
			"item": "War Is a Racket", "tags": []any{"war", "politics"}, "clear": []any{"subtitle"},
		})
	})

	item := suite.Call(t, "item_get", map[string]any{"item": "War Is a Racket"})
	if tags := acctest.Strs(t, item["tags"], "tags"); !slices.Contains(tags, "acceptance-test") {
		t.Errorf("tags = %v, want the edit to be visible", tags)
	}
	if item["subtitle"] != "The Antiwar Classic" {
		t.Errorf("subtitle = %v", item["subtitle"])
	}
}

// clear blanks a field rather than setting it.
func TestItemEditClear(t *testing.T) {
	suite.Call(t, "item_edit", map[string]any{"item": "The Arms of Krupp", "publisher": "Temporary"})
	suite.Call(t, "item_edit", map[string]any{"item": "The Arms of Krupp", "clear": []any{"publisher"}})
	t.Cleanup(func() {
		suite.Call(t, "item_edit", map[string]any{"item": "The Arms of Krupp", "publisher": "Little, Brown"})
	})

	if item := suite.Call(t, "item_get", map[string]any{"item": "The Arms of Krupp"}); item["publisher"] != nil {
		t.Errorf("publisher = %v, want cleared", item["publisher"])
	}
}

func TestItemEditNothingToDo(t *testing.T) {
	if msg := suite.CallErr(t, "item_edit", map[string]any{"item": "Foundation"}); msg == "" {
		t.Error("an edit with no fields should be refused")
	}
}

func TestItemRescan(t *testing.T) {
	out := suite.Call(t, "item_rescan", map[string]any{"item": "Foundation"})

	// NOTHING, ADDED, UPDATED, REMOVED or UPTODATE
	result := acctest.Str(out["result"])
	if !slices.Contains([]string{"NOTHING", "ADDED", "UPDATED", "REMOVED", "UPTODATE"}, result) {
		t.Errorf("item_rescan result = %q, want one of the documented values", result)
	}
}

// no cover was ever set, so removing one is a no-op that must still succeed.
// Removal has to be asked for: a call with nothing to set is refused rather
// than read as "take the cover away".
func TestItemCoverRemove(t *testing.T) {
	if msg := suite.CallErr(t, "item_cover_edit", map[string]any{"item": "A Brief History of Vice"}); msg == "" {
		t.Error("item_cover_edit with neither url, file nor remove should be refused")
	}

	out := suite.Call(t, "item_cover_edit", map[string]any{"item": "A Brief History of Vice", "remove": true})

	// read back: the book has no cover once it is removed
	if cover, ok := out["cover"].(string); !ok || cover != "" {
		t.Errorf("item_cover_edit cover = %v, want none", out["cover"])
	}
}

// embedding rewrites the audio tags in the background; the tool waits for
// it and reads the tags back (journey 11 follows one through a rescan).
func TestItemEmbedMetadata(t *testing.T) {
	keepAudioFiles(t, "A Brief History of Vice")
	out := suite.Call(t, "item_embed_metadata", map[string]any{"item": "A Brief History of Vice", "backup": true})

	if embedded := acctest.BoolOf(out["embedded"]); !embedded {
		t.Errorf("item_embed_metadata = %v, want embedded", out)
	}
}

func TestItemPodcastGuards(t *testing.T) {
	// a podcast is not a book, and the book-only tools must say so
	if msg := suite.CallErr(t, "item_chapters_set", map[string]any{
		"item":     "Behind the Bastards",
		"chapters": []any{map[string]any{"title": "x", "start_s": 0}},
	}); msg == "" {
		t.Error("item_chapters_set should refuse a podcast")
	}
}

// item_edit with items sends one payload per item under mediaPayload; a
// flattened entry crashes the server outright rather than erroring, so this
// is worth exercising against the real thing.
func TestItemEditMany(t *testing.T) {
	titles := []any{"The Arms of Krupp", "A Brief History of Vice", "War Is a Racket"}

	out := suite.Call(t, "item_edit", map[string]any{
		"library": "Non-Fiction", "items": titles, "genres": []any{"Batch Genre"},
	})
	if n := acctest.Num(t, out["items_updated"], "items_updated"); n != 3 || !acctest.BoolOf(out["updated"]) {
		t.Errorf("items_updated = %d, want 3: %v", n, out)
	}
	if sent := acctest.Strs(t, out["items"], "items"); len(sent) != 3 {
		t.Errorf("items = %v, want the three titles", sent)
	}
	t.Cleanup(func() {
		suite.Call(t, "item_edit", map[string]any{
			"library": "Non-Fiction", "items": titles, "genres": []any{"History"},
		})
	})

	for _, title := range titles {
		item := suite.Call(t, "item_get", map[string]any{"item": title})
		if genres := acctest.Strs(t, item["genres"], "genres"); !slices.Contains(genres, "Batch Genre") {
			t.Errorf("%v genres = %v, want the edit applied", title, genres)
		}
	}

	// the server survived, which a flattened payload would not have
	if info := suite.Call(t, "server_info", nil); info["version"] == nil {
		t.Error("the server stopped answering after a batch update")
	}
}

func TestItemEditManyValidation(t *testing.T) {
	if msg := suite.CallErr(t, "item_edit", map[string]any{"items": []any{}}); msg == "" {
		t.Error("an empty item list should be refused")
	}
	if msg := suite.CallErr(t, "item_edit", map[string]any{"items": []any{"Foundation"}}); !strings.Contains(msg, "nothing to change") {
		t.Errorf("an edit with no fields: %s", msg)
	}
	many := []any{"Foundation", "Second Foundation"}
	if msg := suite.CallErr(t, "item_edit", map[string]any{"library": "Fiction", "items": many, "title": "Zzyzx One Title"}); !strings.Contains(msg, "title is one item's own") {
		t.Errorf("one title on two books: %s", msg)
	}
	if msg := suite.CallErr(t, "item_edit", map[string]any{"library": "Fiction", "item": "Foundation", "items": many, "year": "1951"}); !strings.Contains(msg, "one or the other") {
		t.Errorf("item beside items: %s", msg)
	}
	if got := suite.Call(t, "item_get", map[string]any{"library": "Fiction", "item": "Foundation"}); got["title"] != "Foundation" || got["year"] != "1951" {
		t.Errorf("a refused edit changed Foundation: %v", got)
	}
}

// One change on a book and two podcasts in a call: the shows change with the
// book, each sent by the route an edit of one item uses, and a change they
// already have changes nothing.
func TestItemEditManyWithPodcasts(t *testing.T) {
	titles := []any{"Behind the Bastards", "War Is a Racket", "Well There's Your Problem"}
	tagged := func() int {
		n := 0
		for _, title := range titles {
			// an item with no tags answers without the list
			if slices.Contains(acctest.RowsOfAny(suite.Call(t, "item_get", map[string]any{"item": title})["tags"]), any("zzyzx-many")) {
				n++
			}
		}
		return n
	}
	t.Cleanup(func() {
		_, _ = suite.Invoke("item_edit", map[string]any{"items": titles, "remove_tags": []any{"zzyzx-many"}})
	})

	out := suite.Call(t, "item_edit", map[string]any{"items": titles, "add_tags": []any{"zzyzx-many"}})
	if n := acctest.Num(t, out["items_updated"], "items_updated"); n != 3 || tagged() != 3 {
		t.Errorf("add_tags = %v, and %d of the 3 carry the tag", out, tagged())
	}
	out = suite.Call(t, "item_edit", map[string]any{"items": titles, "add_tags": []any{"zzyzx-many"}})
	if n := acctest.Num(t, out["items_updated"], "items_updated"); n != 0 || acctest.BoolOf(out["updated"]) {
		t.Errorf("a tag they all carry, added again = %v", out)
	}
	out = suite.Call(t, "item_edit", map[string]any{"items": titles, "remove_tags": []any{"zzyzx-many"}})
	if n := acctest.Num(t, out["items_updated"], "items_updated"); n != 3 || tagged() != 0 {
		t.Errorf("remove_tags = %v, and %d still carry the tag", out, tagged())
	}
}

// item_get on a podcast takes three branches a book never does: the episode
// listing, the per-episode audio files, and chapters that live on the episodes
// rather than the item. None were covered.
func TestItemGetPodcast(t *testing.T) {
	out := suite.Call(t, "item_get", map[string]any{"item": "Behind the Bastards", "files": true, "chapters": true})

	if out["type"] != "podcast" {
		t.Errorf("type = %v, want podcast", out["type"])
	}
	episodes := acctest.Rows(t, out["episodes"], "episodes")
	if len(episodes) == 0 {
		t.Fatal("no episodes on a podcast item_get")
	}
	if total := acctest.Num(t, out["episode_total"], "episode_total"); total != len(episodes) {
		t.Errorf("episode_total = %d but %d episodes returned", total, len(episodes))
	}

	// files=true on a podcast lists the downloaded episodes' audio, which comes
	// from a different field than a book's tracks
	tracks := acctest.Rows(t, out["track_list"], "track_list")
	if len(tracks) != len(episodes) {
		t.Errorf("track_list = %d, want one per downloaded episode (%d)", len(tracks), len(episodes))
	}
	for _, tr := range tracks {
		if codec := acctest.Str(tr["codec"]); codec == "" {
			t.Errorf("no codec probed on %v", tr)
		}
	}

	// a podcast's chapters belong to its episodes, so the item's own list is
	// empty rather than missing - the schema says where to look instead
	chapters := out["chapter_list"]
	if chapters == nil {
		t.Error("chapter_list is absent even though chapters was asked for")
	}
	if got := acctest.Rows(t, chapters, "chapter_list"); len(got) != 0 {
		t.Errorf("chapter_list = %v, want empty on a podcast", got)
	}
}

// item_send_ebook lists the e-readers the key's account can send to and sends
// the book's main ebook by the server's mail settings, which this container
// has none of: the server's refusal is the answer.
func TestItemSendEbook(t *testing.T) {
	admin := adminClient(t)
	settings, err := client.Record(admin.EmailGetSettings(ctx))
	if err != nil {
		t.Fatal(err)
	}
	before := abs.EmailUpdateEReaderDevicesRequest{EreaderDevices: pointer.From(settings.Settings).EreaderDevices}
	if _, err := admin.EmailUpdateEReaderDevices(ctx, abs.EmailUpdateEReaderDevicesRequest{EreaderDevices: append(slices.Clone(before.EreaderDevices), abs.EreaderDevice{Name: "Zzyzx Reader", Email: "reader@zzyzx.test", AvailabilityOption: "adminOrUp"})}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.EmailUpdateEReaderDevices(ctx, before) })

	out := suite.Call(t, "item_send_ebook", map[string]any{"item": "Foundation", "library": "Fiction"})
	if !slices.Contains(acctest.Strs(t, out["devices"], "devices"), "Zzyzx Reader") || acctest.BoolOf(out["sent"]) {
		t.Errorf("the device list = %v", out)
	}
	if msg := suite.CallErr(t, "item_send_ebook", map[string]any{"item": "Foundation", "library": "Fiction", "device": "zzyzx reader"}); !strings.Contains(msg, "SMTP") {
		t.Errorf("sending with no mail server set up: %s", msg)
	}
	if msg := suite.CallErr(t, "item_send_ebook", map[string]any{"item": "Leviathan Wakes", "library": "Fiction", "device": "Zzyzx Reader"}); !strings.Contains(msg, "has no ebook") {
		t.Errorf("a book with no ebook: %s", msg)
	}
}
