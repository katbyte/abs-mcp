package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/katbyte/abs-mcp/sdk/abs"
	mcpregistry "github.com/katbyte/go-kt/mcp/registry"
	"github.com/katbyte/go-kt/pointer"
	"github.com/katbyte/pandorest/client"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// auditIn is what every audit takes: which library, and how much to return.
// There is no check parameter - the tool name is the check.
type auditIn struct {
	Library string `json:"library,omitempty" jsonschema:"library name or id; default every library"`
	Limit   int    `json:"limit,omitempty"   jsonschema:"maximum findings to return, default 100, at most 1000"`
}

// auditLimitMax caps every audit's limit: a caller asking for a million rows
// gets a thousand, and total_findings still says how many there are.
const auditLimitMax = 1000

// auditLimit is mcpregistry.LimitOr capped at auditLimitMax.
func auditLimit(limit, def int) int {
	return min(mcpregistry.LimitOr(limit, def), auditLimitMax)
}

type auditFinding struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Author string `json:"author,omitempty"`
	Path   string `json:"path,omitempty"`
	Detail string `json:"detail,omitempty"`
	// set by the audits that report more than one kind of problem
	Problem string `json:"problem,omitempty" jsonschema:"audit_podcasts: no_episodes or stale_feed"`
}

type auditOut struct {
	Check    string         `json:"check"`
	Scanned  int            `json:"items_scanned"`
	Found    int            `json:"total_findings"`
	Findings []auditFinding `json:"findings"       jsonschema:"capped at limit; total_findings is the real count"`
}

// auditSpec names one audit tool and the predicate behind it. Splitting the
// checks this way costs tools but buys tool selection: the name says what it
// finds, and the description says what fixes it.
type auditSpec struct {
	Tool, Check, Description string
}

var auditSpecs = []auditSpec{
	{
		"audit_unmatched", "unmatched",
		"Find books never matched to a metadata provider: no asin and no isbn, so nothing else can be filled in automatically. Fix with item_match to see the candidates, then item_match_apply on the one that is actually the right book. A book that has been looked at and has nothing to match, a recording no provider sells, is given the provider tag's none value, zz-provider:none unless the server's --provider-tag changes the prefix (item_edit add_tags, with items for many), and is not reported again.",
	},
	{
		"audit_issues", "issues",
		"Find items whose folder is missing from disk or holds no playable media. These are broken records rather than metadata gaps. A folder renamed or moved on a server that did not follow it leaves its old record here and a new one beside it: library_issues_merge puts the two back together, progress and all. What is really gone is removed with library_issues_remove, or item_delete one at a time.",
	},
	{
		"audit_no_audio", "no_audio",
		"Find items with no audio tracks at all, usually an ebook-only folder that landed in an audiobook library.",
	},
	{
		"audit_path", "path",
		"Find items whose folder name disagrees with their title or author: a wrong match, a chapter tag or series placeholder left as the title, a pen name under the real name's folder, a book filed under another author, or a year earlier than the one the folder carries ('Dune (1965)' holding a book dated 1959: a recording is never older than the book). Subtitles, series prefixes, disc and edition markers are set aside first, and series, genre and lowercase shelf folders are not taken for author folders. Compare item_get with the path before fixing: the folder is usually right, and item_edit sets the title.",
	},
}

// podcastChecks are the checks audit_podcasts runs, each a problem a finding
// names: they are one tool because both are a look at one podcast's feed.
var podcastChecks = []string{"no_episodes", "stale_feed"}

// missingFields are the checks that are all the same question - is this field
// empty - and so are one tool with a parameter rather than nine tools. The
// audits above each have logic of their own, which is why they are separate.
//
// chapters is here because "no chapters" is a gap like any other, but it is
// the one that applies judgement: only multi-hour books are worth flagging.
var missingFields = []string{
	"cover", "description", "narrator", "series", "author",
	"genres", "year", "publisher", "language", "chapters",
}

// auditCheck returns (detail, true) when the item is suspect.
type auditCheck func(it *abs.LibraryItemMinified) (string, bool)

// rulePathSeries is audit_path holding a book to the series its record
// places it in.
const rulePathSeries = "path-series"

// AuditRules are the audit rules a server can leave out (Options.AuditSkip),
// each with what it reports. The audits hold a library to one collector's way
// of keeping it, and every rule is on unless it is named: the ones here are
// that collector's taste, where the rest find mistakes.
var AuditRules = map[string]string{
	rulePathSeries: "audit_path: a book the record places in a series, in a folder that does not say so",
}

// auditSkips is the rules a server was asked to leave out, as they are
// named, or an error for one that is no rule: a typo would otherwise leave
// the rule on and say nothing.
func auditSkips(asked []string) ([]string, error) {
	var out []string
	for _, a := range asked {
		rule := strings.ToLower(strings.TrimSpace(a))
		if rule == "" {
			continue
		}
		if _, ok := AuditRules[rule]; !ok {
			return nil, fmt.Errorf("unknown audit rule %q: the rules that can be left out are %s", a, strings.Join(slices.Sorted(maps.Keys(AuditRules)), ", "))
		}
		out = append(out, rule)
	}
	return out, nil
}

// skips reports whether this server leaves the named audit rule out.
func (r *registry) skips(rule string) bool {
	return slices.Contains(r.opts.AuditSkip, rule)
}

func registerAuditTools(r *registry) {
	gen := r.gen
	prov := r.providerConfig()
	// the checks as this server runs them
	checkFor := func(name string) auditCheck {
		if name == "path" {
			return r.pathRules().check
		}
		return prov.auditCheck(name)
	}

	// One tool per audit rather than one tool with eighteen switches: a model
	// picks "find the books with no cover" far more reliably than it picks
	// one audit tool with check="cover", and --allow-tools audit_* still loads
	// the family in one go.
	for _, spec := range auditSpecs {
		if _, ok := auditChecksByName[spec.Check]; !ok {
			panic("audit spec references unknown check " + spec.Check) // a build-time mistake
		}
		if spec.Tool == "audit_path" {
			continue // registerPathAudit, for its files option
		}

		add(r, readTool, &mcp.Tool{
			Name:        spec.Tool,
			Description: spec.Description,
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in auditIn) (*mcp.CallToolResult, auditOut, error) {
			libs, err := resolveLibraries(ctx, gen, in.Library)
			if err != nil {
				return nil, auditOut{}, err
			}

			out := auditOut{Check: spec.Check, Findings: []auditFinding{}}
			limit := auditLimit(in.Limit, 100)
			for i := range libs {
				if err := runCheck(ctx, gen, prov, &libs[i], spec.Check, limit, &out); err != nil {
					return nil, auditOut{}, err
				}
			}

			return nil, out, nil
		})
	}

	add(r, readTool, &mcp.Tool{
		Name: "audit_podcasts",
		Description: "Find podcasts that need a look, each finding's problem saying which. no_episodes: nothing downloaded; fill it with podcast_feed_episodes then podcast_episode_download, or podcast_check_new. " +
			"stale_feed: the newest episode came out more than 90 days ago, the feed was never checked, or there is no feed url; the show may have ended, or the feed url may be dead: check with podcast_feed_episodes.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in auditIn) (*mcp.CallToolResult, auditOut, error) {
		libs, err := resolveLibraries(ctx, gen, in.Library)
		if err != nil {
			return nil, auditOut{}, err
		}

		out := auditOut{Check: "podcasts", Findings: []auditFinding{}}
		limit := auditLimit(in.Limit, 100)
		for n, check := range podcastChecks {
			part := auditOut{}
			for i := range libs {
				if err := runCheck(ctx, gen, prov, &libs[i], check, limit, &part); err != nil {
					return nil, auditOut{}, err
				}
			}
			// each check looks at every item: they are counted once
			if n == 0 {
				out.Scanned = part.Scanned
			}
			out.Found += part.Found
			for _, f := range part.Findings {
				if len(out.Findings) < limit {
					f.Problem = check
					out.Findings = append(out.Findings, f)
				}
			}
		}

		return nil, out, nil
	})

	type missingIn struct {
		auditIn
		Field string `json:"field" jsonschema:"cover, description, narrator, series, author, genres, year, publisher, language or chapters. description also reports a stub: under 120 characters, a short credit line such as 'Read by Paul Heck', or only a url"`
	}
	add(r, readTool, &mcp.Tool{
		Name: "audit_missing",
		Description: "Find items with a metadata field left empty: " + strings.Join(missingFields, ", ") + "; for description, also one that says nothing (under 120 characters, a short credit line such as 'Read by Paul Heck', or a bare url). " +
			"chapters only reports books over two hours, where the absence actually hurts. " +
			"Fix most of them with item_match_apply, covers with item_cover_search then item_cover_edit, chapters with item_chapters_set, " +
			"and anything the providers cannot supply with item_edit, which takes items to change many at once.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in missingIn) (*mcp.CallToolResult, auditOut, error) {
		field := strings.ToLower(strings.TrimSpace(in.Field))
		if !slices.Contains(missingFields, field) {
			return nil, auditOut{}, fmt.Errorf("unknown field %q; choose one of: %s", in.Field, strings.Join(missingFields, ", "))
		}

		libs, err := resolveLibraries(ctx, gen, in.Library)
		if err != nil {
			return nil, auditOut{}, err
		}

		out := auditOut{Check: field, Findings: []auditFinding{}}
		limit := auditLimit(in.Limit, 100)
		for i := range libs {
			if err := runCheck(ctx, gen, prov, &libs[i], field, limit, &out); err != nil {
				return nil, auditOut{}, err
			}
		}

		return nil, out, nil
	})

	type allRow struct {
		Audit string `json:"audit"`
		Field string `json:"field,omitempty" jsonschema:"pass this to audit_missing"`
		Found int    `json:"found"`
	}
	type allNotRun struct {
		Audit  string `json:"audit"`
		Field  string `json:"field,omitempty"`
		Reason string `json:"reason"`
	}
	type allIn struct {
		Library string `json:"library,omitempty" jsonschema:"library name or id; default every library"`
		Deep    bool   `json:"deep,omitempty"    jsonschema:"also run audit_covers, audit_unembedded, audit_matched, audit_abridged and audit_unplayable, which fetch something for every item and can take minutes on a large library, and count audit_chapters and audit_whitespace whole, reading every book's chapters and file names"`
	}
	type allOut struct {
		Scanned       int         `json:"items_scanned"`
		Total         int         `json:"total_findings"`
		Audits        []allRow    `json:"audits"                   jsonschema:"every audit with something to report, worst first; call that audit for the worklist"`
		Clean         []string    `json:"clean"                    jsonschema:"audits that ran and found nothing"`
		Skipped       []string    `json:"skipped,omitempty"        jsonschema:"audits not run: the five that fetch something for every item, unless deep is set; with deep, audit_matched and audit_abridged when a library's provider is not an Audible store and --providers is not set"`
		NotApplicable []string    `json:"not_applicable,omitempty" jsonschema:"audits that cannot find anything in the libraries asked about: the book audits when every one holds podcasts, the podcast audits when every one holds books. Neither run nor clean"`
		NotRun        []allNotRun `json:"not_run,omitempty"        jsonschema:"every audit in skipped and not_applicable, with why"`
		Partial       []allNotRun `json:"partial,omitempty"        jsonschema:"audits run in part, their count covering only some of their problems, with what was left out and why"`
	}
	add(r, readTool, &mcp.Tool{
		Name: "audit_all",
		Description: "Run every audit and return only the counts, so one call says where a library needs work; call the individual audit for the worklist. Start here after a scan. " +
			"The per-item checks, audit_missing for every field, audit_chapters, audit_duplicates, audit_spelling, audit_authors, audit_narrators, audit_series, audit_genres and audit_whitespace all run. " +
			"audit_covers, audit_unembedded, audit_matched, audit_abridged and audit_unplayable fetch something for every item, so they run only with deep and are reported as skipped otherwise; audit_chapters without deep counts only one chapter over a long book, as the rest needs every chaptered book read whole, and audit_whitespace without deep counts titles, names and the folders of each item's path, but not the folders inside a book or its file names, which need every book read whole; both say so under partial. " +
			"An audit that cannot find anything in the libraries asked about, a book audit over podcasts or a podcast audit over books, is listed as not applicable rather than clean; not_run says why each audit left out was left out.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in allIn) (*mcp.CallToolResult, allOut, error) {
		libs, err := resolveLibraries(ctx, gen, in.Library)
		if err != nil {
			return nil, allOut{}, err
		}

		found := map[string]int{}
		dups := newDupCollector()
		spellings := newSpellingCounts(spellingFields)
		roles := newRoleCounts()
		narrators := newSpellingCounts([]string{"narrators"})
		var gaps gapsOut
		var series seriesOut
		seriesNamesCount := newSpellingCounts([]string{"series"})
		seriesAuthors := map[string]string{}
		listedSeries := map[string]bool{}
		numbering := newNumberingCollector()
		var authors authorsOut
		authorNames := newSpellingCounts([]string{"authors"})
		genres := newGenresCollector()
		genres.prov = prov
		chapters := chapterSweep{singleOnly: !in.Deep}
		whitespace := whitespaceSweep{namesOnly: !in.Deep}
		var people joinedNames // roles and narrators read names, which the listing joins
		authorAsTitle := auditChecksByName["author_as_title"]
		noEpisodes := auditChecksByName["no_episodes"]
		var covers coversOut
		var embedded auditOut
		unplayable := newUnplayableOut()
		var unplayableRows []unplayableFinding
		var matched matchedOut
		// audit_matched refuses a library whose asins would all come back not
		// found, and deep skips it for the same reason rather than count them
		var noLookup error
		for i := 0; i < len(libs) && noLookup == nil; i++ {
			noLookup = prov.lookupRefusal(nil, &libs[i])
		}
		// and audit_abridged one whose stores give no edition lengths
		var abridged abridgedOut
		var noStore error
		for i := 0; i < len(libs) && noStore == nil; i++ {
			noStore = abridgedRefusal(prov, nil, &libs[i])
		}
		out := allOut{Audits: []allRow{}, Clean: []string{}}
		for i := range libs {
			lib := &libs[i]
			// one pass over the library evaluating every predicate and
			// feeding every collector, rather than one pass per audit
			var feeds []abs.LibraryItemID // podcasts stale_feed has to see whole
			if err := eachItem(ctx, gen, lib.Id, abs.LibraryGetLibraryItemsOptions{}, func(it *abs.LibraryItemMinified) bool {
				out.Scanned++
				for _, spec := range auditSpecs {
					if _, suspect := checkFor(spec.Check)(it); suspect {
						found[spec.Tool]++
					}
				}
				if staleFeedNeedsRecord(it) {
					feeds = append(feeds, it.Id)
				} else if _, suspect := staleFeed(it, nil); suspect {
					found["audit_podcasts"]++
				}
				if _, suspect := noEpisodes(it); suspect {
					found["audit_podcasts"]++
				}
				for _, field := range missingFields {
					if _, suspect := auditChecksByName[field](it); suspect {
						found["audit_missing/"+field]++
					}
				}
				if _, suspect := authorAsTitle(it); suspect {
					authors.Counts.AuthorAsTitle++
				}
				dups.add(it)
				spellings.add(namedBook{LibraryItemMinified: it})
				if !people.hold(it) {
					roles.add(namedBook{LibraryItemMinified: it})
					narrators.add(namedBook{LibraryItemMinified: it})
				}
				genres.add(it)
				numbering.add(it)
				chapters.add(it)
				whitespace.add(it)
				return true
			}); err != nil {
				return nil, allOut{}, err
			}
			if err := podcastRecords(ctx, gen, feeds, func(it *abs.LibraryItemExpanded) {
				if _, suspect := staleFeed(new(it.Minified()), it.Media.Episodes); suspect {
					found["audit_podcasts"]++
				}
			}); err != nil {
				return nil, allOut{}, err
			}
			if err := chapters.resolve(ctx, gen); err != nil {
				return nil, allOut{}, err
			}
			if err := whitespace.resolve(ctx, gen); err != nil {
				return nil, allOut{}, err
			}
			if err := people.resolve(ctx, gen, lib.Id, func(b namedBook) {
				roles.add(b)
				narrators.add(b)
			}); err != nil {
				return nil, allOut{}, err
			}

			// the audits that need more than the listing: one query per
			// multi-book series, and the author records, both small next
			// to the sweep. A limit of 0 keeps the counts and no rows.
			if err := sweepSeriesGaps(ctx, gen, lib, 0, &gaps); err != nil {
				return nil, allOut{}, err
			}
			if err := seriesNames(ctx, gen, lib, &series, seriesNamesCount, seriesAuthors, listedSeries, false); err != nil {
				return nil, allOut{}, err
			}
			if err := authorRecords(ctx, gen, lib, &authors, authorNames); err != nil {
				return nil, allOut{}, err
			}
			if in.Deep {
				if err := sweepCoverLocal(ctx, gen, lib.Id, coverLocalScope{Tolerance: defaultCoverTolerance, MinPixels: defaultCoverMinPixels}, &covers); err != nil {
					return nil, allOut{}, err
				}
				if err := sweepUnembedded(ctx, gen, lib, 0, &embedded); err != nil {
					return nil, allOut{}, err
				}
				if err := sweepUnplayable(ctx, gen, lib, nil, &unplayable, &unplayableRows); err != nil {
					return nil, allOut{}, err
				}
				if noLookup == nil {
					if _, err := sweepMatched(ctx, gen, prov, lib, matchedScope{}, &matched); err != nil {
						return nil, allOut{}, err
					}
				}
				if noStore == nil {
					if err := sweepAbridged(ctx, gen, prov, lib, &abridged); err != nil {
						return nil, allOut{}, err
					}
				}
			}
		}
		if err := numbering.resolve(ctx, gen); err != nil {
			return nil, allOut{}, err
		}
		if err := unlistedSeries(ctx, gen, numbering, listedSeries, &series, seriesNamesCount, seriesAuthors, false); err != nil {
			return nil, allOut{}, err
		}
		spellings.dropMarkers(prov)
		dupGroups, incomplete, err := dups.settle(ctx, gen)
		if err != nil {
			return nil, allOut{}, err
		}
		found["audit_duplicates"] = len(dupGroups) + len(incomplete)
		found["audit_spelling"] = spellings.findingCount() + len(oddLanguages(spellings))
		found["audit_narrators"] = len(roles.findings()) + narrators.findingCount()
		found["audit_series"] = gaps.Found + len(withSeriesAuthors(seriesNamesCount.report("series"), seriesAuthors)) + len(series.Odd) + len(numbering.findings()) + len(numbering.titleFindings())
		found["audit_authors"] = authors.Counts.AuthorAsTitle + len(authors.Records) + authorNames.findingCount()
		found["audit_genres"] = genres.findings(5, 0).Found
		found["audit_chapters"] = len(chapters.rows)
		found["audit_whitespace"] = len(whitespace.rows)
		if in.Deep {
			found["audit_covers"] = covers.Found
			found["audit_unembedded"] = embedded.Found
			found["audit_matched"] = matched.Found
			found["audit_abridged"] = abridged.Found
			found["audit_unplayable"] = len(unplayableRows)
		}

		// an audit that can only fire for a book says nothing about a
		// library of podcasts: it is not applicable there, not clean
		hasBooks := slices.ContainsFunc(libs, func(l abs.Library) bool { return !l.IsPodcast() })
		hasPodcasts := slices.ContainsFunc(libs, func(l abs.Library) bool { return l.IsPodcast() })
		notRun := func(tool, field, reason string) {
			out.NotRun = append(out.NotRun, allNotRun{Audit: tool, Field: field, Reason: reason})
		}
		report := func(tool, field string) {
			name := strings.TrimSpace(tool + " " + field)
			switch scope := allScope(tool, field); {
			case scope == "book" && !hasBooks:
				out.NotApplicable = append(out.NotApplicable, name)
				notRun(tool, field, "only a book can have this, and every library asked about holds podcasts")
				return
			case scope == "podcast" && !hasPodcasts:
				out.NotApplicable = append(out.NotApplicable, name)
				notRun(tool, field, "only a podcast can have this, and every library asked about holds books")
				return
			}
			key := tool
			if field != "" {
				key += "/" + field
			}
			switch n := found[key]; {
			case n > 0:
				out.Audits = append(out.Audits, allRow{Audit: tool, Field: field, Found: n})
				out.Total += n
			// files it could not read are no clean library: partial says so
			case tool == "audit_unplayable" && unplayable.UncheckedCount > 0:
			default:
				out.Clean = append(out.Clean, name)
			}
		}
		for _, spec := range auditSpecs {
			report(spec.Tool, "")
		}
		report("audit_podcasts", "")
		for _, field := range missingFields {
			report("audit_missing", field)
		}
		for _, tool := range []string{"audit_chapters", "audit_duplicates", "audit_spelling", "audit_authors", "audit_narrators", "audit_series", "audit_genres", "audit_whitespace"} {
			report(tool, "")
		}
		// a cover that could not be read is no clean cover: say how many,
		// or an outage reads as a library with nothing wrong
		if in.Deep && covers.Skipped > 0 {
			out.Partial = append(out.Partial, allNotRun{Audit: "audit_covers", Reason: fmt.Sprintf("%d covers could not be read or judged, and are not counted: run audit_covers for each one and why", covers.Skipped)})
		}
		// and a file that could not be read is not known to play
		if in.Deep && unplayable.UncheckedCount > 0 {
			out.Partial = append(out.Partial, allNotRun{Audit: "audit_unplayable", Reason: fmt.Sprintf("%d audio files could not be read, and whether they play is not known: run audit_unplayable for each one and why", unplayable.UncheckedCount)})
		}
		if !in.Deep && hasBooks {
			out.Partial = append(out.Partial,
				allNotRun{Audit: "audit_chapters", Reason: "counted one chapter over a long book only: chapters past the end, out of order or short need every chaptered book read whole, fifty to a request: pass deep, or run audit_chapters"},
				allNotRun{Audit: "audit_whitespace", Reason: "counted titles, names and the folders of each item's path only: the folders inside a book, a disc's, and its file names need every book read whole, fifty to a request: pass deep, or run audit_whitespace"})
		}
		for _, deep := range []struct{ tool, why string }{
			{"audit_covers", "reads every cover file, one request per book: pass deep to run it"},
			{"audit_unembedded", "fetches every audio file's tags: pass deep to run it"},
			{"audit_matched", "asks the provider about every matched book: pass deep to run it"},
			{"audit_abridged", "searches the store for every book: pass deep to run it"},
			{"audit_unplayable", "reads the start of every audio file that can be locked: pass deep to run it"},
		} {
			switch {
			case deep.tool == "audit_matched" && in.Deep && noLookup != nil:
				deep.why = noLookup.Error()
			case deep.tool == "audit_abridged" && in.Deep && noStore != nil:
				deep.why = noStore.Error()
			case in.Deep || !hasBooks:
				report(deep.tool, "")
				continue
			}
			out.Skipped = append(out.Skipped, deep.tool)
			notRun(deep.tool, "", deep.why)
		}
		slices.SortFunc(out.Audits, func(a, b allRow) int {
			if a.Found != b.Found {
				return b.Found - a.Found
			}
			if a.Audit != b.Audit {
				return strings.Compare(a.Audit, b.Audit)
			}
			return strings.Compare(a.Field, b.Field)
		})

		return nil, out, nil
	})

	type dupIn struct {
		Library string `json:"library,omitempty" jsonschema:"library name or id; default all libraries"`
		Limit   int    `json:"limit,omitempty"   jsonschema:"maximum rows of each list to return - groups, incomplete, split and candidates - default 50, at most 1000"`
	}
	add(r, readTool, &mcp.Tool{
		Name: "audit_duplicates",
		Description: "Find items that appear to be the same work: sharing an asin, an isbn, or a title and author, any one of them, so a matched copy and an unmatched copy of one book are found together. Two copies with different asins are never grouped: those are editions (a full-cast and a single-narrator recording), not duplicates. " +
			"An asin names one recording and joins whatever it names. A title and author, or an isbn - the print edition's, which every recording of it carries - groups no copies anything tells apart, as a false group costs a deletion and a false split only a look: the readers each part names sharing no name (the narrator field, a 'Last, First' pair read as one name, or a folder's brackets, which on a book folder name its reader unless they are a year, an edition, a format, a source such as '(Audible)', a language, a note on the copy or the author); a number in their names ('Vol. 17', 'Part 2', 'CD1', 'Book One', '#3') or a place in one series (the folder's 'Series - 03 -', a number the folder opens with inside a series folder, or the series field), whatever the folders say, so one book numbered in two orders is kept apart too; folders that name different books ('Foundation' and 'Foundation and Empire', both titled Foundation; an article, '&', the server's {narrator} braces, a note such as '- Copy' and a trailing author's name are set aside first); one holding audio and the other none, an ebook; or lengths spreading more than 15% among the key's own copies, further than one recording goes. A title and author more than 50 copies share is a tag's placeholder, not a book, and joins none of them. " +
			"split lists every title and author, and every isbn, whose copies were kept in more than one part, or beside a copy incomplete reports: how many copies it has, the first twenty parts, and what keeps each two parts apart, worked out between them. Nothing a title or isbn joins is dropped. Most are two readings or two books; a part a listen proves one recording is a duplicate the rules kept apart. split is not counted in total_findings. " +
			"The copies under each key are taken longest first, each joining the copies closest to it in length first, so the groups do not depend on the listing's order and a copy with no asin joins the edition it matches. Each group lists every copy with size, duration and path so you can pick which to keep. " +
			"incomplete lists copies that are not a second copy but a bad one: more than 15% shorter than a copy they share a title and author, an asin or an isbn with, and holding only some of its tracks, in play order, each the same length to the second; where the copy holds few tracks, or under a quarter of the other's, each must share its file name or size too, and a longer folder that only plays the book twice, the tracks and one file of them all, holds nothing it lacks. It is read against the fullest copy of the other part - the most tracks - and ten such copies at most. Each is one row, saying what joined them and naming the first five files it lacks, and is left out of the groups, which are made again without it until no new one turns up, four rounds at most. A record whose folder is gone or holds nothing playable has only a stale length and stale files: its length does not keep it out of a group, it is never judged incomplete or whole, and audit_issues reports it. " +
			"candidates lists pairs no key joins that are probably one recording, each with why: the same title once edition labels, brackets and subtitles are set aside, under the same author (or filed in one folder that names the author of one of them), or under another with lengths within 4%; or one's album tag naming the other's title, lengths within 1%. Two copies naming different readers, numbered apart in their names or in one series, or with lengths too far apart for the evidence, are left out, and so is a copy incomplete reports. Copies sharing a title and author are in groups or split, and here only where their folders alone kept them apart, the two naming no different readers, with lengths within 4%, likely one recording ('Treason' filed under 'A Planet Called Treason', 0.7% apart), saying so: the closest such pair a copy, five a title. " +
			"A candidate is a lead, not a finding: confirm it with item_compare_audio before deleting either. They are counted in total_candidates, not total_findings; the groups and incomplete rows are findings, and audit_all counts both.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in dupIn) (*mcp.CallToolResult, dupOut, error) {
		libs, err := resolveLibraries(ctx, gen, in.Library)
		if err != nil {
			return nil, dupOut{}, err
		}

		collector := newDupCollector()
		for i := range libs {
			if err := eachItem(ctx, gen, libs[i].Id, abs.LibraryGetLibraryItemsOptions{}, func(it *abs.LibraryItemMinified) bool {
				collector.add(it)
				return true
			}); err != nil {
				return nil, dupOut{}, err
			}
		}

		// an incomplete copy is a bad copy, not a duplicate: the groups are
		// made again without it, and the candidates leave it out
		groups, incomplete, err := collector.settle(ctx, gen)
		if err != nil {
			return nil, dupOut{}, err
		}
		reported := map[string]bool{}
		for _, row := range incomplete {
			reported[row.Items[0].ID] = true
		}
		candidates, err := collector.candidates(ctx, gen, groups, reported)
		if err != nil {
			return nil, dupOut{}, err
		}
		out := dupOut{
			Scanned: len(collector.items), Found: len(groups) + len(incomplete), Groups: []dupGroup{},
			IncompleteFound: len(incomplete), Incomplete: []dupIncomplete{},
			SplitFound: len(collector.splits), Split: []dupSplit{},
			CandidatesFound: len(candidates), Candidates: []dupCandidate{},
		}
		limit := auditLimit(in.Limit, 50)
		out.Groups = append(out.Groups, groups[:min(len(groups), limit)]...)
		out.Incomplete = append(out.Incomplete, incomplete[:min(len(incomplete), limit)]...)
		out.Split = append(out.Split, collector.splits[:min(len(collector.splits), limit)]...)
		out.Candidates = append(out.Candidates, candidates[:min(len(candidates), limit)]...)

		return nil, out, nil
	})
}

type dupGroup struct {
	Key   string        `json:"key"   jsonschema:"what the copies share: asin, isbn, title+author, or several of them joined by a comma"`
	Items []itemSummary `json:"items"`
}

type dupOut struct {
	Scanned         int             `json:"items_scanned"`
	Found           int             `json:"total_findings"   jsonschema:"groups and incomplete rows, before limit; candidates are not counted here"`
	Groups          []dupGroup      `json:"groups"           jsonschema:"each group is one work with several copies"`
	IncompleteFound int             `json:"total_incomplete" jsonschema:"incomplete copies, before limit"`
	SplitFound      int             `json:"total_split"      jsonschema:"titles and isbns split, before limit; not findings"`
	Split           []dupSplit      `json:"split"            jsonschema:"each title and author, and each isbn, whose copies the groups kept in more than one part: how many copies, the first twenty parts, and what kept the parts apart. Two readings or two books are why most are split; a part that is one recording after all, which a listen settles, is a duplicate the rules kept apart"`
	Incomplete      []dupIncomplete `json:"incomplete"       jsonschema:"a copy holding only some of another copy's tracks, in play order, each the same length to the second: not a second copy but a bad one with files missing, and left out of the groups. Keep the whole copy, or fill this one in from it"`
	CandidatesFound int             `json:"total_candidates" jsonschema:"candidate pairs, before limit"`
	Candidates      []dupCandidate  `json:"candidates"       jsonschema:"pairs no key joins that are probably one recording: leads to confirm with item_compare_audio, not findings"`
}

// dupCollector files each item under everything that would make two items
// the same work - its asin, its isbn, and its title and author - and joins
// the items that share any of them. A priority chain (the asin, else the
// isbn, else the title) put a matched copy and the unmatched copy scanned in
// beside it under different keys, and that is the duplicate a library
// collects most. It holds the summary rather than the item: a whole library
// is here until the sweep ends, and the summary is what the answer carries.
type dupCollector struct {
	items     []itemSummary
	asins     []string                   // each item's asin, "" when it has none
	readers   []map[string]bool          // each item's narrators, by name key
	facts     []candidateFacts           // what the title rules read of each book: its readers in brackets, its folder's book, its numbers
	byKey     map[string][]int           // key -> the items filed under it, in sweep order
	apart     []dupPair                  // pairs far apart in length, for incomplete: a title's or isbn's the groups kept apart, an asin's they joined
	excluded  map[int]bool               // the copies incomplete reported, left out of the groups
	titleKeys []string                   // each item's title key, "" for none
	splits    []dupSplit                 // each title whose copies the groups kept apart, and why
	tracks    map[string][]abs.AudioFile // the audio files of books read for incomplete, by id
	close     []dupClose                 // pairs kept apart only on uncertain evidence, their lengths near enough for one recording
}

// dupClose is two copies one title joined, kept apart on evidence a listen
// settles - folders naming different books, brackets naming no known reader
// - with lengths within 4% of each other: likely one recording, a candidate.
type dupClose struct {
	i, j int
	why  string
}

// dupSplit is a title whose copies the groups kept in more than one part:
// every copy it joins is here, grouped or alone, so nothing a title joins is
// lost to a rule that kept it out, and why says what kept the parts apart.
type dupSplit struct {
	Key        string          `json:"key"                  jsonschema:"the title and author, or the isbn, the copies share"`
	Copies     int             `json:"copies"               jsonschema:"how many copies share it"`
	Parts      [][]itemSummary `json:"parts"                jsonschema:"its copies as the groups left them, each part the ones one group holds or one alone; the first twenty parts"`
	Incomplete []itemSummary   `json:"incomplete,omitempty" jsonschema:"its copies incomplete reports, left out of the parts"`
	Why        []string        `json:"why"                  jsonschema:"what keeps the parts apart, worked out between them: different asins, readers sharing no name (the narrator field, or a folder's brackets), a number in the names or a place in a series, folders naming different books, one holding no audio, lengths further apart than one recording goes, a placeholder title"`
}

// dupPair is two copies read for incomplete, and what joined them: a
// title and author, an asin or an isbn.
type dupPair struct {
	i, j int
	by   string
}

const (
	// dupWhyMax is how many reasons a split row gives
	dupWhyMax = 6
	// dupSplitParts is how many parts a split row lists
	dupSplitParts = 20
	// dupPlaceholderMax is how many copies a title and author may share
	// and still be read as one book: more is a tag's placeholder,
	// "Audiobook" by "Unknown", and joins nothing
	dupPlaceholderMax = 50
	// dupClosePerKey is how many close pairs one title gives candidates
	dupClosePerKey = 5
)

// dupApartMax is how many copies, the closest in length first, a copy is
// kept apart from and read against for incomplete: a title many books
// share, a tag's placeholder, would otherwise read every pair's files.
const dupApartMax = 10

// dupTitleLength is how far apart, as a share of the longest, the lengths of
// copies joined by title alone may be. Further apart they are not one
// recording: another reading, an abridgement, or a copy with files missing,
// which incomplete reports.
const dupTitleLength = 0.15

func newDupCollector() *dupCollector {
	return &dupCollector{byKey: map[string][]int{}}
}

func (d *dupCollector) add(it *abs.LibraryItemMinified) {
	d.items = append(d.items, summarize(it))
	m := it.Media.Metadata
	i := len(d.items) - 1
	asin := strings.ToUpper(strings.TrimSpace(m.Asin))
	d.asins = append(d.asins, asin)
	d.facts = append(d.facts, candidateFacts{})
	if it.MediaType == "book" {
		d.facts[i] = candidateFactsOf(&d.items[i])
	}
	// each reader the field names - the listing joins names with commas, so
	// "Planer, Nigel" arrives in two, and is read as one name - and "Full
	// Cast", "Unknown", "Various", "Audible" as none
	readers := map[string]bool{}
	for _, n := range readerNames(m.NarratorDisplay()) {
		if len(candidateWords(n)) == 0 || candidateLabel.MatchString(n) || candidateNoName.MatchString(n) {
			continue
		}
		if k := vocabKey("narrators", n); k != "" {
			readers[k] = true
		}
	}
	d.readers = append(d.readers, readers)
	var keys []string
	if asin != "" {
		keys = append(keys, "asin:"+asin)
	}
	if isbn := strings.ReplaceAll(strings.TrimSpace(m.Isbn), "-", ""); isbn != "" {
		keys = append(keys, "isbn:"+isbn)
	}
	// an item with no title shares nothing with another untitled one
	d.titleKeys = append(d.titleKeys, "")
	if title := strings.ToLower(strings.TrimSpace(m.Title)); title != "" {
		d.titleKeys[i] = "title:" + title + "|" + strings.ToLower(strings.TrimSpace(m.AuthorDisplay()))
		keys = append(keys, d.titleKeys[i])
	}
	for _, k := range keys {
		d.byKey[k] = append(d.byKey[k], i)
	}
}

// groups joins the items that share a key into groups of more than one,
// sorted by what they share. The asins are joined first, then the isbns,
// then the titles, and two items with different asins are never joined: an
// unmatched copy goes with the first matched edition its title reaches. An
// asin names one recording and joins whatever it names; a title or an isbn,
// which every recording of a print edition carries, does not join two
// readings: where both name their readers and no reader is shared, they are
// two recordings of one book - a full-cast and a single-narrator set, kept
// on purpose - not one held twice. Nor two books a bad title made alike,
// nor copies whose lengths spread more than 15%, which are not one
// recording, nor an ebook and a recording. The evidence is strong or weak:
// the readers, pooled from the fields and the folders' brackets, a number in
// the names or a place in one series keep two copies apart without a word;
// folders that merely name different books keep them apart too, and a pair
// of those near enough in length is a candidate, as a listen settles it. The
// copies under each key are taken longest first, each trying the copies
// before it closest in length first, so the groups do not depend on the
// listing's order and a copy with no asin joins the edition it matches.
// The copies excluded, which incomplete found to be bad copies, join none.
func (d *dupCollector) groups() []dupGroup {
	parent := make([]int, len(d.items))
	asin := slices.Clone(d.asins) // for each root, the asin its group carries
	readers := make([]map[string]bool, len(d.items))
	members := make([][]int, len(d.items)) // for each root, its items
	for i := range readers {
		readers[i] = maps.Clone(d.readers[i]) // for each root, every reader its group names
		members[i] = []int{i}
		parent[i] = i
	}
	d.apart, d.splits, d.close = nil, nil, nil
	find := func(i int) int {
		for parent[i] != i {
			parent[i] = parent[parent[i]]
			i = parent[i]
		}
		return i
	}
	keys := make([]string, 0, len(d.byKey))
	for k := range d.byKey {
		keys = append(keys, k)
	}
	slices.Sort(keys) // asin: before isbn: before title:

	// spread is how far apart the known lengths of the copies are, as a
	// share of the longest
	spread := func(copies ...[]int) float64 {
		lo, hi := 0, 0
		for _, c := range copies {
			for _, i := range c {
				if n := d.lengthOf(i); n > 0 {
					lo, hi = cmp.Or(min(lo, n), n), max(hi, n)
				}
			}
		}
		if lo == 0 {
			return 0
		}
		return float64(hi-lo) / float64(hi)
	}
	// evidence is what tells one set of copies from another, and why: their
	// readers, pooled, sharing no name, or any copy of one another book than
	// any of the other - strong, or weak, a folder naming another book
	evidence := func(xs, ys []int) (strong bool, why string) {
		facts := func(c []int) []*candidateFacts {
			out := make([]*candidateFacts, 0, len(c))
			for _, x := range c {
				out = append(out, &d.facts[x])
			}
			return out
		}
		if apart, readers := readersApart(facts(xs), facts(ys)); apart {
			return true, readers
		}
		for _, x := range xs {
			for _, y := range ys {
				bs, bw := d.facts[x].bookConflict(&d.facts[y], true)
				if bs != "" {
					return true, bs
				}
				why = cmp.Or(why, bw)
			}
		}
		return false, why
	}
	// fullest is the copy another may be cut from: the one with the most
	// tracks, the longest of those, and one whose length is known - a
	// record whose folder is gone has stale tracks
	fullest := func(c []int) int {
		return slices.MaxFunc(c, func(a, b int) int {
			return cmp.Or(cmp.Compare(min(d.lengthOf(a), 1), min(d.lengthOf(b), 1)), cmp.Compare(d.items[a].Tracks, d.items[b].Tracks), cmp.Compare(d.lengthOf(a), d.lengthOf(b)))
		})
	}
	// farApart reports whether two copies' own lengths are further apart
	// than one recording goes
	farApart := func(a, b int) bool {
		x, y := d.lengthOf(a), d.lengthOf(b)
		return x > 0 && y > 0 && float64(max(x, y)-min(x, y)) > dupTitleLength*float64(max(x, y))
	}
	gap := func(a, b int) int {
		return max(d.items[a].Duration, d.items[b].Duration) - min(d.items[a].Duration, d.items[b].Duration)
	}
	// audioApart reports whether one set of copies holds audio and the
	// other none: an ebook is not a recording of the book it shares a
	// title with
	audioApart := func(xs, ys []int) bool {
		holds := func(c []int) bool {
			return slices.ContainsFunc(c, func(i int) bool { return d.items[i].Duration > 0 || d.items[i].Tracks > 0 })
		}
		return len(xs) > 0 && len(ys) > 0 && holds(xs) != holds(ys)
	}

	for _, k := range keys {
		by, _, _ := strings.Cut(k, ":")
		// a title, or an isbn - the print edition's, which every recording of
		// it carries - joins only copies nothing tells apart; an asin names
		// one recording and joins whatever it names
		byTitle := by == "title" || by == "isbn"
		keyed := slices.DeleteFunc(slices.Clone(d.byKey[k]), func(i int) bool { return d.excluded[i] })
		// a title and author this many copies share is a tag's placeholder,
		// not a book: it joins none of them, and split says so
		if by == "title" && len(keyed) > dupPlaceholderMax {
			continue
		}
		inKey := map[int]bool{}
		for _, i := range keyed {
			inKey[i] = true
		}
		// the copies of a group filed under this key: a title's length rule
		// is measured over them, as an asin or isbn has accepted its own
		onKey := func(r int) []int {
			return slices.DeleteFunc(slices.Clone(members[r]), func(i int) bool { return !inKey[i] })
		}
		// longest first, so the whole copy is the one the others join, and
		// the groups do not depend on the listing's order
		slices.SortStableFunc(keyed, func(a, b int) int {
			return cmp.Or(cmp.Compare(d.items[b].Duration, d.items[a].Duration), strings.Compare(d.items[a].ID, d.items[b].ID))
		})
		closeN := 0
		// each copy is tried against every group before it, not the first
		// copy alone: where the first is another reading or another book of
		// the series, two copies after it may still be one. The closest in
		// length first, and each group once
		for x, m := range keyed {
			earlier := slices.Clone(keyed[:x])
			slices.SortStableFunc(earlier, func(a, b int) int {
				return cmp.Or(cmp.Compare(gap(a, m), gap(b, m)), strings.Compare(d.items[a].ID, d.items[b].ID))
			})
			tried, apart, closeOne := map[int]bool{}, 0, false
			for _, e := range earlier {
				ra, rb := find(e), find(m)
				if ra == rb || tried[ra] {
					continue
				}
				tried[ra] = true
				if asin[ra] != "" && asin[rb] != "" && asin[ra] != asin[rb] {
					continue
				}
				if byTitle && len(readers[ra]) > 0 && len(readers[rb]) > 0 && !sharesKey(readers[ra], readers[rb]) {
					continue
				}
				if byTitle && audioApart(onKey(ra), onKey(rb)) {
					continue
				}
				if byTitle && spread(onKey(ra), onKey(rb)) > dupTitleLength {
					// for incomplete: the shorter may be the group's
					// fullest copy with files missing. A copy is read
					// against dupApartMax others at most, so a title many
					// books share does not ask for every pair's files
					if y := fullest(onKey(ra)); apart < dupApartMax && farApart(y, m) {
						d.apart = append(d.apart, dupPair{y, m, by})
						apart++
					}
					continue
				}
				if byTitle {
					if strong, why := evidence(members[ra], members[rb]); strong || why != "" {
						// uncertain, and near enough in length for one
						// recording: a candidate, the closest one a copy
						if !strong && !closeOne && closeN < dupClosePerKey && candidateApart(d.items[e].Duration, d.items[m].Duration) <= candidateSameLength && !d.facts[e].otherReader(&d.facts[m]) {
							d.close = append(d.close, dupClose{e, m, why})
							closeOne = true
							closeN++
						}
						continue
					}
				}
				// an asin joins them whatever their lengths; the shorter,
				// further from the group's fullest copy than a recording
				// goes, may be it with files missing
				if y := fullest(members[ra]); !byTitle && farApart(y, m) {
					d.apart = append(d.apart, dupPair{y, m, by})
				}
				parent[rb] = ra
				if asin[ra] == "" {
					asin[ra] = asin[rb]
				}
				maps.Copy(readers[ra], readers[rb])
				members[ra] = append(members[ra], members[rb]...)
			}
		}
	}
	// a title's or isbn's pair that other copies joined after all is in a
	// group; an asin's is in one by design, and read all the same
	d.apart = slices.DeleteFunc(d.apart, func(p dupPair) bool { return p.by != "asin" && find(p.i) == find(p.j) })

	// every title or isbn whose copies ended in more than one part, or a
	// part beside a copy incomplete reports, and what keeps each two parts
	// apart
	fieldReaders := func(c []int) map[string]bool {
		out := map[string]bool{}
		for _, i := range c {
			maps.Copy(out, d.readers[i])
		}
		return out
	}
	reasonBetween := func(xs, ys []int) string {
		ax, ay := map[string]bool{}, map[string]bool{}
		for _, i := range xs {
			if d.asins[i] != "" {
				ax[d.asins[i]] = true
			}
		}
		for _, i := range ys {
			if d.asins[i] != "" {
				ay[d.asins[i]] = true
			}
		}
		rx, ry := fieldReaders(xs), fieldReaders(ys)
		switch {
		case len(ax) > 0 && len(ay) > 0 && !sharesKey(ax, ay):
			return "two editions, with different asins"
		case len(rx) > 0 && len(ry) > 0 && !sharesKey(rx, ry):
			return "their narrator fields name different readers"
		case audioApart(xs, ys):
			return "one holds no audio, an ebook rather than a recording"
		case spread(xs, ys) > dupTitleLength:
			return fmt.Sprintf("lengths %.0f%% apart, further than one recording goes", 100*spread(xs, ys))
		}
		_, why := evidence(xs, ys)
		return why
	}
	for _, k := range keys {
		if !strings.HasPrefix(k, "title:") && !strings.HasPrefix(k, "isbn:") {
			continue
		}
		parts := map[int][]int{}
		var order []int
		var incomplete []itemSummary
		for _, i := range d.byKey[k] {
			if d.excluded[i] {
				incomplete = append(incomplete, d.items[i])
				continue
			}
			r := find(i)
			if parts[r] == nil {
				order = append(order, r)
			}
			parts[r] = append(parts[r], i)
		}
		if len(order) < 2 && (len(order) == 0 || len(incomplete) == 0) {
			continue
		}
		split := dupSplit{Key: k, Copies: len(d.byKey[k]), Incomplete: incomplete, Why: []string{}}
		if strings.HasPrefix(k, "title:") && len(d.byKey[k])-len(incomplete) > dupPlaceholderMax {
			split.Why = append(split.Why, fmt.Sprintf("a title and author %d copies share, a tag's placeholder rather than a book: not joined by it", len(d.byKey[k])-len(incomplete)))
		}
		for a := 0; a < len(order) && a < dupSplitParts; a++ {
			for b := a + 1; b < len(order) && b < dupSplitParts && len(split.Why) < dupWhyMax; b++ {
				if why := reasonBetween(parts[order[a]], parts[order[b]]); why != "" && !slices.Contains(split.Why, why) {
					split.Why = append(split.Why, why)
				}
			}
		}
		if len(incomplete) > 0 {
			split.Why = append(split.Why, "a copy incomplete reports, a bad copy rather than a duplicate")
		}
		for _, r := range order[:min(len(order), dupSplitParts)] {
			part := make([]itemSummary, 0, len(parts[r]))
			for _, i := range parts[r] {
				part = append(part, d.items[i])
			}
			split.Parts = append(split.Parts, part)
		}
		d.splits = append(d.splits, split)
	}

	byRoot := map[int][]int{}
	for i := range d.items {
		r := find(i)
		byRoot[r] = append(byRoot[r], i)
	}
	// what each group shares: every key two of its items are filed under
	shared := map[int][]string{}
	for _, k := range keys {
		counted := map[int]int{}
		for _, m := range d.byKey[k] {
			counted[find(m)]++
		}
		for r, n := range counted {
			if n > 1 {
				shared[r] = append(shared[r], k)
			}
		}
	}
	var out []dupGroup
	for r, members := range byRoot {
		if len(members) < 2 {
			continue
		}
		g := dupGroup{Key: strings.Join(shared[r], ", ")}
		for _, m := range members {
			g.Items = append(g.Items, d.items[m])
		}
		out = append(out, g)
	}
	slices.SortFunc(out, func(a, b dupGroup) int {
		if a.Key != b.Key {
			return strings.Compare(a.Key, b.Key)
		}
		return strings.Compare(a.Items[0].ID, b.Items[0].ID)
	})
	return out
}

// exclude leaves copies out of the groups: the ones incomplete found to be
// bad copies, reported there and not as duplicates.
func (d *dupCollector) exclude(ids map[string]bool) {
	d.excluded = map[int]bool{}
	for i := range d.items {
		if ids[d.items[i].ID] {
			d.excluded[i] = true
		}
	}
}

// lengthOf is an item's length, 0 when it is not known: a record whose
// folder is gone, or holds nothing playable, keeps a length that says
// nothing.
func (d *dupCollector) lengthOf(i int) int {
	if d.items[i].Missing || d.items[i].Invalid {
		return 0
	}
	return d.items[i].Duration
}

// sharesKey reports whether two sets have a key in common.
func sharesKey(a, b map[string]bool) bool {
	for k := range a {
		if b[k] {
			return true
		}
	}
	return false
}

type seriesGap struct {
	ID       string        `json:"id"`
	Name     string        `json:"name"`
	Author   string        `json:"author,omitempty"`
	Books    int           `json:"books"`
	Have     []string      `json:"have"               jsonschema:"sequence numbers present, in order"`
	Missing  []string      `json:"missing"            jsonschema:"whole numbers absent between the lowest and the highest present, outliers aside"`
	Outliers []string      `json:"outliers,omitempty" jsonschema:"numbers far from the rest of the series, a year or a date typed as the sequence (#2019 beside #1 and #2): fix the book's number with item_edit. The gaps are read without them"`
	Unlinked []gapUnlinked `json:"unlinked,omitempty" jsonschema:"audit_series only: books already in the library whose folder carries a missing number but which are not in the series; suggest is the series value for item_edit add_series"`
	Merged   *gapMerged    `json:"merged,omitempty"   jsonschema:"audit_series only: when names reports this series as one of several spellings, what is still missing once they are one series"`
}

// gapUnlinked is a missing number that is not missing at all: the book is on
// the shelf under the right folder and simply not linked to the series.
type gapUnlinked struct {
	Missing string `json:"missing"`
	ID      string `json:"id"`
	Path    string `json:"path"`
	Suggest string `json:"suggest" jsonschema:"the series value for item_edit add_series"`
}

// gapMerged is a gap read across every spelling of the series at once.
type gapMerged struct {
	With    []string `json:"with"    jsonschema:"the other spellings the names section joins this series with"`
	Missing []string `json:"missing" jsonschema:"numbers still absent once the spellings are one series; empty when the other spelling fills every gap"`
}

type gapsOut struct {
	Scanned int         `json:"series_scanned"`
	Found   int         `json:"total_findings" jsonschema:"series with gaps, before limit"`
	Series  []seriesGap `json:"series"`
}

// sweepSeriesGaps checks every multi-book series in a book library for
// interior gaps and numbers far from the rest, counting them all and keeping
// at most limit as rows. A podcast library has no series and is skipped.
func sweepSeriesGaps(ctx context.Context, gen *abs.Client, lib *abs.Library, limit int, out *gapsOut) error {
	if lib.IsPodcast() {
		return nil
	}
	series, err := allSeries(ctx, gen, lib.Id)
	if err != nil {
		return err
	}
	for j := range series {
		s := &series[j]
		out.Scanned++
		// an interior gap needs a book on either side of it
		if len(s.Books) < 2 {
			continue
		}

		// the series listing carries no sequence numbers, and neither does a
		// plain item listing: only an item query filtered by the series does
		// (see docs/README.md)
		res, err := client.Record(gen.LibraryGetLibraryItems(ctx, lib.Id, abs.LibraryGetLibraryItemsOptions{Limit: new(len(s.Books)), Filter: abs.ListFilter("series", string(s.Id))}))
		if err != nil {
			return err
		}

		have, nums := seriesNumbers(res.Results, s.Id)
		missing := missingBetween(nums)
		_, outliers := splitOutliers(nums)
		if len(missing) == 0 && len(outliers) == 0 {
			continue
		}
		out.Found++
		if len(out.Series) >= limit {
			continue
		}
		row := seriesGap{ID: string(s.Id), Name: s.Name, Books: len(s.Books), Have: have, Missing: missing}
		if row.Missing == nil {
			row.Missing = []string{}
		}
		for _, n := range outliers {
			row.Outliers = append(row.Outliers, strconv.FormatFloat(n, 'f', -1, 64))
		}
		if len(res.Results) > 0 {
			filledMinified(&res.Results[0])
			row.Author = res.Results[0].Media.Metadata.AuthorDisplay()
		}
		out.Series = append(out.Series, row)
	}
	return nil
}

// seriesSequences returns the numeric sequence numbers items carry for the
// series seriesID, in order, and the whole numbers missing between the lowest
// and the highest. Only interior gaps count: a series whose first book is #3
// is not assumed to be missing #1 and #2, and decimal sequences (novellas such
// as 4.5) never create a gap.
//
// items must come from a series-filtered query; the series listing and plain
// item listings both return metadata with no sequence at all.
func seriesSequences(items []abs.LibraryItemMinified, seriesID abs.SeriesID) (have, missing []string) {
	have, nums := seriesNumbers(items, seriesID)
	return have, missingBetween(nums)
}

// seriesNumbers is the sequence numbers items carry for the series seriesID,
// as written and as numbers, both in order and each number once. A list
// filtered by a series gives each book that series alone.
func seriesNumbers(items []abs.LibraryItemMinified, seriesID abs.SeriesID) (have []string, nums []float64) {
	seen := map[float64]string{}
	for i := range items {
		media := pointer.From(items[i].Media)
		ref := pointer.From(pointer.From(media.Metadata).Series)
		if ref.Id != seriesID {
			continue
		}
		n, ok := sequenceNumber(ref.Sequence)
		if !ok {
			continue
		}
		if _, dup := seen[n]; !dup {
			seen[n] = ref.Sequence
		}
	}
	if len(seen) == 0 {
		return nil, nil
	}

	nums = make([]float64, 0, len(seen))
	for n := range seen {
		nums = append(nums, n)
	}
	slices.Sort(nums)
	for _, n := range nums {
		have = append(have, seen[n])
	}
	return have, nums
}

// sequenceNumber reads a series sequence as a number. "inf" and "NaN" parse
// as floats and are not a place in a series; walking up to infinity one book
// at a time never ends.
func sequenceNumber(s string) (float64, bool) {
	n, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || math.IsInf(n, 0) || math.IsNaN(n) {
		return 0, false
	}
	return n, true
}

// outlierSpan is how far past its count a series' numbers may spread before
// the ones far from the rest are set aside: twenty numbers a book, and never
// less than two hundred, so a collector holding five books of a forty-book
// series still has its gaps read.
const (
	outlierSpanPerBook = 20
	outlierSpanMin     = 200
)

// splitOutliers sets aside the numbers far from the rest of a sorted list: a
// year or a date typed as the sequence (#2019 beside #1 and #2) would
// otherwise read as two thousand missing books, and a date as twenty million.
// While the numbers spread further than the count allows, they are cut at
// their widest jump and the smaller side is set aside.
func splitOutliers(nums []float64) (kept, outliers []float64) {
	kept = nums
	for len(kept) > 1 && kept[len(kept)-1]-kept[0] > float64(max(outlierSpanMin, outlierSpanPerBook*len(kept))) {
		cut := 1
		for i := 2; i < len(kept); i++ {
			if kept[i]-kept[i-1] > kept[cut]-kept[cut-1] {
				cut = i
			}
		}
		if cut < len(kept)-cut { // the low side is smaller; on a tie the high one goes, a year being the usual stray
			outliers = append(outliers, kept[:cut]...)
			kept = kept[cut:]
		} else {
			outliers = append(outliers, kept[cut:]...)
			kept = kept[:cut]
		}
	}
	slices.Sort(outliers)
	return kept, outliers
}

// missingBetween is the whole numbers absent between the lowest and the
// highest of a sorted list: interior gaps only, a fraction such as 4.5
// never opens one, and the outliers are left out.
func missingBetween(nums []float64) []string {
	nums, _ = splitOutliers(nums)
	if len(nums) == 0 {
		return nil
	}
	seen := make(map[float64]bool, len(nums))
	for _, n := range nums {
		seen[n] = true
	}
	var missing []string
	for n := math.Ceil(nums[0]); n < nums[len(nums)-1]; n++ {
		if !seen[n] {
			missing = append(missing, strconv.FormatFloat(n, 'f', -1, 64))
		}
	}
	return missing
}

// bookOnlyChecks never fire for a podcast, so a podcast library is neither
// swept for them nor asked with a book filter its own filters do not know.
var bookOnlyChecks = map[string]bool{
	"unmatched": true, "author_as_title": true, "no_audio": true,
	"narrator": true, "series": true, "year": true, "publisher": true, "chapters": true,
	"path": true,
}

// podcastOnlyChecks never fire for a book.
var podcastOnlyChecks = map[string]bool{"stale_feed": true, "no_episodes": true}

// bookOnlyAudits are the audits beyond the per-item checks that look at
// books alone.
var bookOnlyAudits = map[string]bool{
	"audit_authors": true, "audit_narrators": true, "audit_series": true, "audit_genres": true, "audit_chapters": true,
	"audit_covers": true, "audit_unembedded": true, "audit_matched": true, "audit_abridged": true, "audit_unplayable": true,
}

// allScope is the kind of library an audit_all row can find anything in:
// "book", "podcast", or "" for either.
func allScope(tool, field string) string {
	check := field
	if field == "" {
		if i := slices.IndexFunc(auditSpecs, func(s auditSpec) bool { return s.Tool == tool }); i >= 0 {
			check = auditSpecs[i].Check
		}
	}
	switch {
	case bookOnlyChecks[check], bookOnlyAudits[tool]:
		return "book"
	case podcastOnlyChecks[check], tool == "audit_podcasts":
		return "podcast"
	}
	return ""
}

// runCheck evaluates one named predicate over a library, using the server's
// own filter when it has one (far cheaper than a sweep) and paging otherwise.
func runCheck(ctx context.Context, gen *abs.Client, prov providerConfig, lib *abs.Library, name string, limit int, out *auditOut) error {
	if lib.IsPodcast() && bookOnlyChecks[name] {
		return nil
	}
	check := prov.auditCheck(name)

	// a podcast library's listing ignores the missing filters and answers
	// with every podcast, so only issues, which it does know, is asked
	// there; everything else is swept
	if filter := nativeFilter[name]; filter != "" && (!lib.IsPodcast() || name == "issues") {
		// the filtered query says how many match, not how many were looked
		// at; the library's size is one more request, for one row
		all, err := client.Record(gen.LibraryGetLibraryItems(ctx, lib.Id, abs.LibraryGetLibraryItemsOptions{Limit: new(1), Minified: "1"}))
		if err != nil {
			return err
		}
		out.Scanned += all.Total

		// once the worklist is full only the count is wanted, and a limit of 0
		// would mean "no limit" to the server: ask for one row and keep none
		remaining := max(limit-len(out.Findings), 1)
		each := client.EachItem(ctx, func(it abs.LibraryItemMinified) error {
			filledMinified(&it)
			// the predicate has the last word, as it has in audit_all: a row
			// the filter let through that the predicate clears is not a finding
			detail, suspect := check(&it)
			if !suspect {
				out.Found--
				return nil
			}
			if len(out.Findings) < limit {
				out.Findings = append(out.Findings, finding(&it, detail))
			}

			return nil
		}, "results")
		res, err := client.Record(gen.LibraryGetLibraryItems(each, lib.Id, abs.LibraryGetLibraryItemsOptions{Limit: new(remaining), Filter: filter, Minified: "1"}))
		if err != nil {
			return err
		}
		out.Found += res.Total
		return nil
	}

	report := func(it *abs.LibraryItemMinified, detail string, suspect bool) {
		if !suspect {
			return
		}
		out.Found++
		if len(out.Findings) < limit {
			out.Findings = append(out.Findings, finding(it, detail))
		}
	}
	var feeds []abs.LibraryItemID // podcasts stale_feed has to see whole
	if err := eachItem(ctx, gen, lib.Id, abs.LibraryGetLibraryItemsOptions{}, func(it *abs.LibraryItemMinified) bool {
		out.Scanned++
		if name == "stale_feed" && staleFeedNeedsRecord(it) {
			feeds = append(feeds, it.Id)
			return true
		}
		detail, suspect := check(it)
		report(it, detail, suspect)
		return true
	}); err != nil {
		return err
	}

	return podcastRecords(ctx, gen, feeds, func(it *abs.LibraryItemExpanded) {
		short := it.Minified()
		detail, suspect := staleFeed(&short, it.Media.Episodes)
		report(&short, detail, suspect)
	})
}

// podcastBatchSize is how many podcasts one batch request asks for: a whole
// podcast carries every episode it holds, which runs to hundreds.
const podcastBatchSize = 10

// podcastRecords fetches podcasts whole, a batch at a time, and hands each to
// fn.
func podcastRecords(ctx context.Context, gen *abs.Client, ids []abs.LibraryItemID, fn func(it *abs.LibraryItemExpanded)) error {
	for chunk := range slices.Chunk(ids, podcastBatchSize) {
		items, err := itemsBatch(ctx, gen, chunk)
		if err != nil {
			return err
		}
		for j := range items {
			fn(&items[j])
		}
	}
	return nil
}

// staleFeedNeedsRecord reports whether stale_feed has to see the whole
// podcast: the listing says how many episodes a podcast holds, not when the
// newest came out.
func staleFeedNeedsRecord(it *abs.LibraryItemMinified) bool {
	return it.IsPodcast() && it.Media.Metadata.FeedUrl != "" && !it.Media.LastEpisodeCheck.IsZero() && it.Media.NumEpisodes > 0
}

// staleFeed is stale_feed's judgement of a podcast and the episodes it holds, which only its whole record carries (staleFeedNeedsRecord).
func staleFeed(it *abs.LibraryItemMinified, episodes []abs.PodcastEpisode) (string, bool) {
	if !it.IsPodcast() {
		return "", false
	}
	if it.Media.Metadata.FeedUrl == "" {
		return "no feed url", true
	}
	if it.Media.LastEpisodeCheck.IsZero() {
		return "feed never checked", true
	}
	// the server stamps lastEpisodeCheck on every check, whatever it
	// finds, so it says the feed was read, not that anything came of it:
	// the newest episode's date is what says the show is still going
	var newest abs.UnixMilli
	for i := range episodes {
		if episodes[i].PublishedAt.After(newest.Time) {
			newest = episodes[i].PublishedAt
		}
	}
	if newest.IsZero() {
		return "", false // nothing held, or nothing dated: no_episodes is the audit for the first
	}
	if age := time.Since(newest.Time); age > staleFeedDays*24*time.Hour {
		return fmt.Sprintf("no new episode in %d days: the newest came out %s", int(age.Hours()/24), fmtDate(newest)), true
	}
	return "", false
}

// findingWhole is an item fetched whole as a finding.
func findingWhole(it *abs.LibraryItemExpanded, detail string) auditFinding {
	return auditFinding{
		ID:     string(it.Id),
		Title:  it.Title(),
		Author: it.Media.Metadata.AuthorDisplay(),
		Path:   it.RelPath,
		Detail: detail,
	}
}

func finding(it *abs.LibraryItemMinified, detail string) auditFinding {
	return auditFinding{
		ID:     string(it.Id),
		Title:  it.Title(),
		Author: it.Media.Metadata.AuthorDisplay(),
		Path:   it.RelPath,
		Detail: detail,
	}
}

// nativeFilter maps checks the server can filter itself to the encoded
// filter value.
var nativeFilter = map[string]string{
	"issues":    "issues",
	"cover":     abs.ListFilter("missing", "cover"),
	"narrator":  abs.ListFilter("missing", "narrators"),
	"series":    abs.ListFilter("missing", "series"),
	"author":    abs.ListFilter("missing", "authors"),
	"genres":    abs.ListFilter("missing", "genres"),
	"year":      abs.ListFilter("missing", "publishedYear"),
	"publisher": abs.ListFilter("missing", "publisher"),
	"language":  abs.ListFilter("missing", "language"),
	"no_audio":  abs.ListFilter("tracks", "none"),
}

const (
	chapterlessMinHours = 2
	staleFeedDays       = 90
	seriesPageSize      = 100
)

// auditCheck is the named audit check as this server runs it: the unmatched
// one leaves out the books the provider tag marks as having nothing to match,
// which only the configured prefix can recognise.
func (p providerConfig) auditCheck(name string) auditCheck {
	check := auditChecksByName[name]
	if name != "unmatched" {
		return check
	}
	return func(it *abs.LibraryItemMinified) (string, bool) {
		if p.markedUnmatchable(it.Media.Tags) {
			return "", false
		}
		return check(it)
	}
}

var auditChecksByName = map[string]auditCheck{
	// a book the provider tag marks as having nothing to match is left out
	// by providerConfig.auditCheck, which knows the server's tag prefix
	"unmatched": func(it *abs.LibraryItemMinified) (string, bool) {
		if it.IsPodcast() {
			return "", false
		}
		m := it.Media.Metadata
		if m.Asin == "" && m.Isbn == "" {
			return "no asin or isbn", true
		}
		return "", false
	},
	"author_as_title": func(it *abs.LibraryItemMinified) (string, bool) {
		if it.IsPodcast() {
			return "", false
		}
		m := it.Media.Metadata
		author := m.AuthorDisplay()
		if author == "" || m.Title == "" {
			return "", false
		}
		// an import that could not find an author sometimes copies the title
		// into the field, which then creates a bogus author record too
		if norm(author) == norm(m.Title) {
			return fmt.Sprintf("author %q is the title", author), true
		}
		return "", false
	},
	"cover": func(it *abs.LibraryItemMinified) (string, bool) {
		if !it.HasCover() {
			return "no cover", true
		}
		return "", false
	},
	"description": func(it *abs.LibraryItemMinified) (string, bool) {
		return stubDescription(it.Media.Metadata.Description)
	},
	"narrator": func(it *abs.LibraryItemMinified) (string, bool) {
		if !it.IsPodcast() && it.Media.Metadata.NarratorDisplay() == "" {
			return "no narrator", true
		}
		return "", false
	},
	"series": func(it *abs.LibraryItemMinified) (string, bool) {
		if !it.IsPodcast() && len(it.Media.Metadata.SeriesDisplay()) == 0 {
			return "no series", true
		}
		return "", false
	},
	"author": func(it *abs.LibraryItemMinified) (string, bool) {
		if it.Media.Metadata.AuthorDisplay() == "" {
			return "no author", true
		}
		return "", false
	},
	"genres": func(it *abs.LibraryItemMinified) (string, bool) {
		if len(it.Media.Metadata.Genres) == 0 {
			return "no genres", true
		}
		return "", false
	},
	"year": func(it *abs.LibraryItemMinified) (string, bool) {
		if !it.IsPodcast() && it.Media.Metadata.PublishedYear == "" {
			return "no published year", true
		}
		return "", false
	},
	"publisher": func(it *abs.LibraryItemMinified) (string, bool) {
		if !it.IsPodcast() && it.Media.Metadata.Publisher == "" {
			return "no publisher", true
		}
		return "", false
	},
	"language": func(it *abs.LibraryItemMinified) (string, bool) {
		if it.Media.Metadata.Language == "" {
			return "no language", true
		}
		return "", false
	},
	"chapters": func(it *abs.LibraryItemMinified) (string, bool) {
		if it.IsPodcast() || it.Media.NumChapters > 0 || it.Media.Duration < chapterlessMinHours*3600 {
			return "", false
		}
		// one unchaptered file cannot be navigated at all; several at least
		// break at track boundaries, so say which this is
		if it.Media.NumTracks == 1 {
			return fmt.Sprintf("one unchaptered %s file: no way to navigate it", fmtDuration(it.Media.Duration)), true
		}
		return fmt.Sprintf("%s of audio in %d files with no chapters", fmtDuration(it.Media.Duration), it.Media.NumTracks), true
	},
	"issues": func(it *abs.LibraryItemMinified) (string, bool) {
		switch {
		case it.IsMissing:
			return "folder missing from disk", true
		case it.IsInvalid:
			return "no playable media in folder", true
		}
		return "", false
	},
	"no_audio": func(it *abs.LibraryItemMinified) (string, bool) {
		if !it.IsPodcast() && it.Media.NumTracks == 0 && it.Media.NumAudioFiles == 0 {
			if it.Media.EbookFormat != "" {
				return "ebook only (" + it.Media.EbookFormat + ")", true
			}
			return "no audio files", true
		}
		return "", false
	},
	"path": checkPath,
	// the listing does not carry episodes: the sweeps fetch the podcasts whose newest episode decides it (staleFeedNeedsRecord)
	"stale_feed": func(it *abs.LibraryItemMinified) (string, bool) { return staleFeed(it, nil) },
	"no_episodes": func(it *abs.LibraryItemMinified) (string, bool) {
		if it.IsPodcast() && it.Media.NumEpisodes == 0 {
			return "no episodes downloaded", true
		}
		return "", false
	},
}

// lastFirstMatch treats "Last, First" folders as matching "First Last".
func lastFirstMatch(folder, author string) bool {
	parts := strings.Fields(author)
	if len(parts) < 2 {
		return false
	}
	return strings.Contains(folder, parts[len(parts)-1]+" "+strings.Join(parts[:len(parts)-1], " "))
}

// norm lowercases and strips punctuation so folder names and metadata
// compare loosely. Accented Latin letters are folded to plain ones; any other
// letter or digit is kept as it is, lower-cased, so a Cyrillic, Greek or
// Japanese title is itself rather than nothing (and SF小説 is not SF映画).
func norm(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '_' || r == '-' || r == '.' || unicode.IsSpace(r):
			b.WriteRune(' ')
		case r > 127:
			if folded := foldLetter(r); folded != "" {
				b.WriteString(folded) // Nesbø is Nesbo, not Nesb
			} else if unicode.IsLetter(r) || unicode.IsDigit(r) {
				b.WriteRune(r)
			}
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// foldLetter is the plain-ASCII spelling of an accented Latin letter, or
// nothing for a rune that is not one. Enough for the names a library holds.
func foldLetter(r rune) string {
	for ascii, accented := range foldTable {
		if strings.ContainsRune(accented, r) {
			return ascii
		}
	}
	return ""
}

var foldTable = map[string]string{
	"a": "àáâãäåāąă", "ae": "æ", "c": "çćčċ", "d": "ďđð", "e": "èéêëēęěė", "g": "ğģ",
	"i": "ìíîïīıį", "l": "łļľ", "n": "ñńňņ", "o": "òóôõöøōőœ", "r": "řŗ", "s": "šşśș", "ss": "ß",
	"t": "ťţț", "th": "þ", "u": "ùúûüūůűų", "y": "ýÿ", "z": "žźż",
}

// errNotBook is returned by tools that only make sense for books.
var errNotBook = errors.New("this item is a podcast, not a book")

// The description field is where importers leave notes: "Read by Paul Heck",
// "Unabridged", the title again, a bare url. None of those is a description,
// and audit_missing description reports them beside the empty ones. HTML is
// stripped first, since the server stores descriptions with markup.
var (
	descriptionTags    = regexp.MustCompile(`<[^>]*>`)
	descriptionCredit  = regexp.MustCompile(`(?i)^(read|narrated|performed|narration|introduction|foreword)\s+by\b`)
	descriptionOnlyURL = regexp.MustCompile(`(?i)^https?://\S+$`)
)

// creditLineMax is the length past which a description that opens with a
// credit is a description with a credit in front ("Introduction by Neil
// Gaiman. In 1666...") rather than a credit line.
const creditLineMax = 240

// stubDescription reports a description that says nothing: empty, shorter
// than descriptionStub, a short credit line, or a bare url.
func stubDescription(raw string) (string, bool) {
	text := strings.TrimSpace(descriptionTags.ReplaceAllString(raw, " "))
	text = strings.Join(strings.Fields(text), " ")
	switch {
	case text == "":
		return "no description", true
	case len(text) < creditLineMax && descriptionCredit.MatchString(text):
		return fmt.Sprintf("description is a credit line: %q", clip(text, 80)), true
	case descriptionOnlyURL.MatchString(text):
		return fmt.Sprintf("description is only a url: %q", clip(text, 80)), true
	case len(text) < descriptionStub:
		return fmt.Sprintf("description is a stub, %d characters: %q", len(text), clip(text, 80)), true
	}
	return "", false
}
