package tools

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg" // without the readers every cover is "unknown format"; main_test.go checks the built program has them
	_ "image/png"
	"io"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/katbyte/abs-mcp/sdk/abs"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// audit_covers is everything wrong with cover art, in five parts. Three come
// from the library alone: a book with no cover, a cover that is not square
// (audiobook art is square by convention, so a tall book-jacket scan stands
// out), and a cover too small to look right. Two come from asking the store
// a matched book came from: a bigger copy of the same picture on offer, and
// a cover that is a different picture from the one the store shows for that
// asin, which is either a wrong match or another edition's art, and either
// way worth a look. The store checks cost a provider request and two image
// fetches per book, so they run over a window of matched books at a time.
//
// item_cover_upgrade does the fix: for each book it fetches the store's
// full-size cover and sets it when it is bigger and, unless told otherwise,
// the same picture as what is there now, so a curated cover is never
// replaced by another edition's art by accident.

const (
	defaultCoverTolerance = 0.1
	defaultCoverMinPixels = 400
	defaultUpgradeFactor  = 1.5
	coverPageSize         = 50
	coverPageMax          = 200
	coverFetchMax         = 32 << 20 // a cover larger than this is not a cover
)

// coverHTTP fetches images from the stores' image hosts.
var coverHTTP = &http.Client{Timeout: 60 * time.Second}

// amazonSize is the size suffix Amazon's image host puts on a URL:
// "51abc._SL500_.jpg" is the 500-pixel rendition of "51abc.jpg".
var amazonSize = regexp.MustCompile(`\._S[A-Z]{1,2}\d+_(\.[a-zA-Z]+)$`)

// fullSizeCoverURL is the store's cover URL without its size suffix, which is
// the original the renditions are made from. A URL of any other shape is
// returned as it is.
func fullSizeCoverURL(u string) string {
	return amazonSize.ReplaceAllString(u, "$1")
}

type coverRow struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Problem  string `json:"problem"               jsonschema:"missing: no cover; ratio: not square (with store, a second row carries the store's square art: item_cover_upgrade square=true takes it); small: narrower than min_pixels; banner: an 'Only from Audible' ribbon across the bottom-right corner; upgrade: the store has the same picture bigger, or has one where the book has none or its file is gone; differs: the store's cover for the book's asin is another picture; skipped: with store, the book could not be compared, why says what failed, and it is not counted as a finding"`
	Width    int    `json:"width,omitempty"`
	Height   int    `json:"height,omitempty"`
	Ratio    string `json:"ratio,omitempty"`
	Why      string `json:"why"`
	StoreW   int    `json:"store_width,omitempty" jsonschema:"the width of the store's full-size cover"`
	StoreURL string `json:"store_url,omitempty"   jsonschema:"the store's full-size cover, for item_cover_edit url= or item_cover_upgrade"`
	FoundIn  string `json:"found_in,omitempty"    jsonschema:"the store that had the asin"`
	Distance string `json:"distance,omitempty"    jsonschema:"differs only: how far apart the two pictures are, 'phash 23, dhash 19'; under about 10 is the same picture"`
	CoverURL string `json:"cover_url,omitempty"   jsonschema:"differs only: the library's cover as the server serves it, to look at beside store_url"`
}

type coverCounts struct {
	Missing int `json:"missing"`
	Ratio   int `json:"ratio"`
	Small   int `json:"small"`
	Banner  int `json:"banner,omitempty"  jsonschema:"only with banner=true"`
	Upgrade int `json:"upgrade,omitempty"`
	Differs int `json:"differs,omitempty"`
}

type coversOut struct {
	Scanned    int         `json:"items_scanned"           jsonschema:"books looked at: every book on the library-wide checks, or past offset 0 the matched books compared"`
	Checked    int         `json:"covers_checked"`
	Skipped    int         `json:"skipped,omitempty"       jsonschema:"covers that could not be judged: a format Go cannot read (webp), or a fetch that failed, the store's included; each such book is also a skipped row saying why. A cover the listing names whose file is gone is missing, not skipped"`
	Store      int         `json:"store_checked,omitempty" jsonschema:"matched books compared with their store: this call's window"`
	Found      int         `json:"total_findings"          jsonschema:"the library-wide findings (at offset 0 only) plus the upgrades and differs in this window; a store ratio row adds the store's art to a ratio finding already counted"`
	Counts     coverCounts `json:"counts"`
	Findings   []coverRow  `json:"findings"`
	NextOffset int         `json:"next_offset,omitempty"   jsonschema:"with store: pass back as offset to compare the next matched books; absent when every one has been compared"`
}

// coverLocalScope is what the library-only sweep judges.
type coverLocalScope struct {
	Tolerance float64
	MinPixels int
	Banner    bool // also fetch each cover and look for the Audible ribbon
	Limit     int  // findings kept; 0 keeps none, as audit_all wants
}

// sweepCoverLocal measures every cover in a library from the library alone:
// the ones missing, not square within tolerance, or narrower than minPixels,
// and with Banner the ones wearing the "Only from Audible" ribbon, which
// costs a fetch of the server's 400-pixel copy of every cover.
func sweepCoverLocal(ctx context.Context, gen *abs.Client, libraryID abs.LibraryID, scope coverLocalScope, out *coversOut) error {
	tolerance, minPixels, limit := scope.Tolerance, scope.MinPixels, scope.Limit
	if err := eachItem(ctx, gen, libraryID, abs.LibraryGetLibraryItemsOptions{}, func(it *abs.LibraryItemMinified) bool {
		if it.IsPodcast() {
			return true
		}
		out.Scanned++
		row := coverRow{ID: string(it.Id), Title: it.Title()}
		if !it.HasCover() { // the listing already says so: no request needed
			row.Problem, row.Why = "missing", "no cover"
			out.Counts.Missing++
			out.add(row, limit)
			return true
		}
		w, h, err := coverSize(ctx, gen, it.Id)
		switch {
		case errors.Is(err, errNoCover):
			// the listing names a cover whose file is gone
			row.Problem, row.Why = "missing", "the cover file is gone"
			out.Counts.Missing++
			out.add(row, limit)
			return true
		case err != nil:
			if ctx.Err() != nil {
				return false // stopped: the sweep answers the context's error
			}
			// one cover that cannot be read is that book's to report, as
			// the store window does: the sweep goes on, and says why
			out.skip(it, err, limit)
			return true
		}
		out.Checked++
		row.Width, row.Height = w, h
		if h > 0 {
			row.Ratio = fmt.Sprintf("%.2f", float64(w)/float64(h))
		}
		switch {
		case h == 0 || w == 0:
			row.Problem, row.Why = "ratio", "cover has no dimensions"
			out.Counts.Ratio++
		case math.Abs(float64(w)/float64(h)-1) > tolerance:
			row.Problem, row.Why = "ratio", fmt.Sprintf("not square (%dx%d)", w, h)
			out.Counts.Ratio++
		case w < minPixels:
			row.Problem, row.Why = "small", fmt.Sprintf("only %dpx wide", w)
			out.Counts.Small++
		}
		if row.Problem != "" {
			out.add(row, limit)
		}
		if !scope.Banner {
			return true
		}
		img, err := libraryCoverImage(ctx, gen, it.Id)
		if err != nil {
			if ctx.Err() != nil {
				return false
			}
			out.skip(it, fmt.Errorf("looking for the ribbon: %w", err), limit)
			return true
		}
		if region, found := findAudibleBanner(img); found {
			banner := coverRow{
				ID: string(it.Id), Title: it.Title(), Width: w, Height: h, Ratio: row.Ratio, Problem: "banner",
				Why: fmt.Sprintf("an 'Only from Audible' ribbon across the bottom-right corner (%.0f%% yellow along the band)", region.Inside*100),
			}
			out.Counts.Banner++
			out.add(banner, limit)
		}
		return true
	}); err != nil {
		return err
	}
	return ctx.Err()
}

func (o *coversOut) add(row coverRow, limit int) {
	o.Found++
	if len(o.Findings) < limit {
		o.Findings = append(o.Findings, row)
	}
}

// skip counts a cover that could not be judged and lists it with why, apart
// from the findings' count.
func (o *coversOut) skip(it *abs.LibraryItemMinified, err error, limit int) {
	o.Skipped++
	if len(o.Findings) < limit {
		o.Findings = append(o.Findings, coverRow{ID: string(it.Id), Title: it.Title(), Problem: "skipped", Why: err.Error()})
	}
}

// storeCover is what the store says about a matched book's cover.
type storeCover struct {
	URL     string // the full-size cover
	Width   int
	Height  int
	FoundIn string
	Hash    coverHash
	Banner  bool // the store's copy wears the "Only from Audible" ribbon
}

// storeCoverFor looks a matched book's asin up at the stores in order and
// measures and hashes the cover the first hit carries. nil when no store
// has the asin or the record has no cover.
func storeCoverFor(ctx context.Context, gen *abs.Client, it *abs.LibraryItemMinified, providers []string) (*storeCover, error) {
	asin := strings.TrimSpace(it.Media.Metadata.Asin)
	for _, provider := range providers {
		results, err := searchBooks(ctx, gen, provider, asin, "", it.Id)
		if err != nil {
			return nil, err
		}
		idx := slices.IndexFunc(results, func(r abs.SearchFindBooksAnswer) bool { return strings.EqualFold(r.Asin, asin) })
		if idx < 0 {
			continue
		}
		if results[idx].Cover == "" {
			return nil, nil
		}
		sc := &storeCover{URL: fullSizeCoverURL(results[idx].Cover), FoundIn: provider}
		w, h, err := remoteImageSize(ctx, sc.URL)
		if err != nil {
			// the full-size guess may not exist; fall back to the rendition
			sc.URL = results[idx].Cover
			if w, h, err = remoteImageSize(ctx, sc.URL); err != nil {
				return nil, fmt.Errorf("%s cover for %s: %w", provider, it.Title(), err)
			}
		}
		sc.Width, sc.Height = w, h
		img, err := remoteImage(ctx, results[idx].Cover) // the rendition is enough to hash and far smaller
		if err != nil {
			return nil, fmt.Errorf("%s cover for %s: %w", provider, it.Title(), err)
		}
		sc.Hash = hashImage(img)
		_, sc.Banner = findAudibleBanner(img)
		return sc, nil
	}
	return nil, nil
}

// libraryCoverImage is the cover as the server serves it, resized to 400
// wide as JPEG, which is small and is a format Go can read whatever the file
// on disk is.
func libraryCoverImage(ctx context.Context, gen *abs.Client, itemID abs.LibraryItemID) (image.Image, error) {
	got, err := gen.LibraryItemGetCover(ctx, itemID, abs.LibraryItemGetCoverOptions{Width: "400", Format: "jpeg"})
	if err != nil {
		return nil, err
	}
	body, _ := got.Reader()
	defer func() { _ = body.Close() }()
	read := &bodyRead{r: body}
	img, _, err := image.Decode(io.LimitReader(read, coverFetchMax))
	switch {
	case read.err != nil:
		return nil, fmt.Errorf("reading the cover: %w", read.err)
	case err != nil:
		return nil, fmt.Errorf("%w: %w", errCoverUnreadable, err)
	}
	return img, nil
}

// errNoCover is a book with no cover file: none named, or the one named gone from disk.
var errNoCover = errors.New("item has no cover")

// errCoverUnreadable is a cover the server sent whole that cannot be decoded: a format Go does not read (webp, avif), or a damaged file. The
// file's problem, not the server's.
var errCoverUnreadable = errors.New("the cover image cannot be decoded")

// coverSize is the size of the cover file on disk, from its first bytes: the server's own answer is a copy cut to 400 wide, the wrong thing to
// measure, so this asks for the file itself. errNoCover when the book has none, errCoverUnreadable for a picture Go cannot read.
func coverSize(ctx context.Context, gen *abs.Client, itemID abs.LibraryItemID) (width, height int, err error) {
	got, err := gen.LibraryItemGetCover(ctx, itemID, abs.LibraryItemGetCoverOptions{Raw: "1"})
	if err != nil {
		if abs.IsNotFound(err) {
			return 0, 0, errNoCover
		}
		return 0, 0, err
	}
	body, _ := got.Reader()
	defer func() { _ = body.Close() }()

	read := &bodyRead{r: body}
	r := bufio.NewReader(read)
	if _, err := r.Peek(1); errors.Is(err, io.EOF) {
		return 0, 0, errNoCover // an empty body: nothing to measure
	}
	cfg, _, err := image.DecodeConfig(r)
	switch {
	case read.err != nil:
		return 0, 0, fmt.Errorf("reading cover for %s: %w", itemID, read.err)
	case err != nil:
		return 0, 0, fmt.Errorf("decoding cover for %s: %w: %w", itemID, errCoverUnreadable, err)
	}

	return cfg.Width, cfg.Height, nil
}

// bodyRead is a reader that keeps the error a read of it failed with, other
// than its end, so a body that broke off is not taken for a bad image.
type bodyRead struct {
	r   io.Reader
	err error
}

func (b *bodyRead) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		b.err = err
	}
	return n, err
}

// libraryCoverHash hashes the cover as the server serves it.
func libraryCoverHash(ctx context.Context, gen *abs.Client, itemID abs.LibraryItemID) (coverHash, error) {
	img, err := libraryCoverImage(ctx, gen, itemID)
	if err != nil {
		return coverHash{}, err
	}
	return hashImage(img), nil
}

// remoteImageSize reads an image's dimensions from its header, closing the
// body as soon as they are known.
func remoteImageSize(ctx context.Context, u string) (width, height int, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, http.NoBody)
	if err != nil {
		return 0, 0, err
	}
	resp, err := coverHTTP.Do(req)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return 0, 0, fmt.Errorf("%s: %s", u, resp.Status)
	}
	cfg, _, err := image.DecodeConfig(bufio.NewReader(resp.Body))
	if err != nil {
		return 0, 0, fmt.Errorf("%s: %w", u, err)
	}
	return cfg.Width, cfg.Height, nil
}

// remoteImage fetches and decodes an image.
func remoteImage(ctx context.Context, u string) (image.Image, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, http.NoBody)
	if err != nil {
		return nil, err
	}
	resp, err := coverHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", u, resp.Status)
	}
	img, _, err := image.Decode(io.LimitReader(resp.Body, coverFetchMax))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", u, err)
	}
	return img, nil
}

// coverStoreScope is which matched books a store comparison covers.
type coverStoreScope struct {
	Providers []string
	Factor    float64 // how much wider the store's must be to count as an upgrade
	Tolerance float64 // how far from square is still square
	Limit     int     // matched books to compare
	Offset    int     // matched books to pass over first
}

// sweepCoverStore compares a window of a library's matched books with their
// store: a bigger copy of the same picture is an upgrade, and so is any
// cover where the book has none; another picture is reported as differing,
// with both images to look at. Says whether more lie past the window.
func sweepCoverStore(ctx context.Context, gen *abs.Client, prov providerConfig, lib *abs.Library, scope coverStoreScope, out *coversOut) (bool, error) {
	if lib.IsPodcast() {
		return false, nil
	}
	providers := prov.providersFor(scope.Providers, lib.Provider)
	return matchedWindow(ctx, gen, lib.Id, bookWindow{Matched: hasASIN, Offset: scope.Offset, Limit: scope.Limit}, func(it *abs.LibraryItemMinified) error {
		out.Store++
		row, err := compareWithStore(ctx, gen, it, prov.providerOrder(it.Media.Tags, providers), scope.Factor, scope.Tolerance)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// one book's store or cover failing is that book's problem: a
			// window that stopped at it could never be got past
			out.Skipped++
			out.Findings = append(out.Findings, coverRow{ID: string(it.Id), Title: it.Title(), Problem: "skipped", Why: err.Error()})
			return nil
		}
		if row == nil {
			return nil
		}
		switch row.Problem {
		case "upgrade":
			out.Counts.Upgrade++
			out.Found++
		case "differs":
			out.Counts.Differs++
			out.Found++
		}
		// a ratio row carries the store's art for a book the library-wide
		// sweep counted already, so it is not counted again
		out.Findings = append(out.Findings, *row) // a window is already a bound: the limit is for the library-wide checks
		return nil
	})
}

// compareWithStore is one book against its store's cover: nil when they
// agree and the store's is not worth having, or when no store has the asin.
func compareWithStore(ctx context.Context, gen *abs.Client, it *abs.LibraryItemMinified, providers []string, factor, tolerance float64) (*coverRow, error) {
	sc, err := storeCoverFor(ctx, gen, it, providers)
	if err != nil || sc == nil {
		return nil, err
	}
	row := coverRow{ID: string(it.Id), Title: it.Title(), StoreW: sc.Width, StoreURL: sc.URL, FoundIn: sc.FoundIn}
	if !it.HasCover() {
		row.Problem, row.Why = "upgrade", fmt.Sprintf("no cover; %s has one %dpx wide", sc.FoundIn, sc.Width)
		return &row, nil
	}
	w, h, err := coverSize(ctx, gen, it.Id)
	switch {
	case errors.Is(err, errNoCover):
		// the listing names a cover and the file is gone: as good as none
		row.Problem, row.Why = "upgrade", fmt.Sprintf("the cover file is gone; %s has one %dpx wide", sc.FoundIn, sc.Width)
		return &row, nil
	case errors.Is(err, errCoverUnreadable):
		w, h = 0, 0 // unreadable on disk (webp): the size is unknown, the picture can still be compared
	case err != nil:
		return nil, fmt.Errorf("the cover's size: %w", err)
	}
	row.Width, row.Height = w, h
	if w > 0 && h > 0 && math.Abs(float64(w)/float64(h)-1) > tolerance {
		// a jacket scan against square store art: the hash would say
		// "different picture", which is true and beside the point. Store
		// art is square by convention, so this is the ratio problem with
		// its fix attached
		row.Problem = "ratio"
		row.Ratio = fmt.Sprintf("%.2f", float64(w)/float64(h))
		row.Why = fmt.Sprintf("not square (%dx%d); %s has square art %dpx wide", w, h, sc.FoundIn, sc.Width)
		return &row, nil
	}
	have, err := libraryCoverHash(ctx, gen, it.Id)
	if err != nil {
		return nil, fmt.Errorf("cover of %s: %w", it.Title(), err)
	}
	p, d := have.distance(sc.Hash)
	if !have.samePicture(sc.Hash) {
		row.Problem = "differs"
		row.Why = fmt.Sprintf("%s shows a different picture for asin %s", sc.FoundIn, strings.TrimSpace(it.Media.Metadata.Asin))
		row.Distance = fmt.Sprintf("phash %d, dhash %d", p, d)
		row.CoverURL = gen.Client.BaseURL + "/api/items/" + string(it.Id) + "/cover"
		return &row, nil
	}
	if w > 0 && float64(sc.Width) >= float64(w)*factor {
		row.Problem = "upgrade"
		row.Why = fmt.Sprintf("same picture, %dpx wide here and %dpx at %s", w, sc.Width, sc.FoundIn)
		row.Distance = fmt.Sprintf("phash %d, dhash %d", p, d)
		return &row, nil
	}
	return nil, nil
}

func registerCoverAudit(r *registry) {
	gen := r.gen
	prov := r.providerConfig()

	type coversIn struct {
		Library   string   `json:"library,omitempty"    jsonschema:"library name or id; default every book library"`
		Tolerance float64  `json:"tolerance,omitempty"  jsonschema:"how far from square counts as square, default 0.1 (a 10% deviation)"`
		MinPixels int      `json:"min_pixels,omitempty" jsonschema:"report covers narrower than this, default 400"`
		Limit     int      `json:"limit,omitempty"      jsonschema:"maximum findings from the library-wide checks, default 50, at most 1000; with store, also how many matched books to compare per call, at most 200, and every store finding among them is reported"`
		Banner    bool     `json:"banner,omitempty"     jsonschema:"also look for the 'Only from Audible' ribbon across the bottom-right corner of every cover: a fetch of the server's 400-pixel copy per cover, found by its colour and angle"`
		Store     bool     `json:"store,omitempty"      jsonschema:"also compare each matched book's cover with its store's: a bigger copy of the same picture is an upgrade, another picture is reported as differing. A provider request and two image fetches per book, so this works through limit matched books per call: pass next_offset back as offset"`
		Offset    int      `json:"offset,omitempty"     jsonschema:"with store: skip this many matched books, counted in the order they were added: a previous call's next_offset. The library-wide checks are reported at offset 0 only"`
		Providers []string `json:"providers,omitempty"  jsonschema:"with store: where to look the asins up, in order, default the server's --providers, else the library's provider, which must then be an Audible store"`
		Factor    float64  `json:"factor,omitempty"     jsonschema:"with store: how much wider the store's cover must be to count as an upgrade, default 1.5"`
	}
	add(r, readTool, &mcp.Tool{
		Name: "audit_covers",
		Description: "Everything wrong with cover art. Missing: no cover. Ratio: not square, so a tall book-jacket scan (audiobook art is square by convention). Small: narrower than min_pixels. " +
			"These read every cover file's header, one request per item with a cover, so audit_all runs this only with deep. " +
			"With banner=true, every cover is fetched small and checked for the 'Only from Audible' ribbon across its bottom-right corner, found by colour and angle. " +
			"With store=true, two more: upgrade, where the book's store has the same picture bigger (or has one where the book has none), with the full-size url for item_cover_edit or item_cover_upgrade; and differs, where the store's cover for the book's asin is another picture, which is a wrong match or another edition's art, with both images to look at and how far apart they are; a cover that is not square is reported as ratio with the store's square art attached rather than as differs, since square is the convention and the store's art is the fix. " +
			"Same or different is decided by perceptual hash (a DCT hash, with a difference hash as a second opinion), so a resize, a recompression or a shaved border is still the same picture. The store checks work through limit matched books per call, counting only books with an asin, in the order they were added; next_offset says when there are more, and a call past offset 0 reports only its store rows. A book whose store or cover cannot be fetched is a skipped row saying why, and the rest are still compared. " +
			"Fix a missing, tall or small cover with item_cover_search then item_cover_edit, and an upgrade with item_cover_upgrade.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in coversIn) (*mcp.CallToolResult, coversOut, error) {
		tolerance := in.Tolerance
		if tolerance <= 0 {
			tolerance = defaultCoverTolerance
		}
		minPixels := in.MinPixels
		if minPixels <= 0 {
			minPixels = defaultCoverMinPixels
		}
		limit := auditLimit(in.Limit, coverPageSize)
		factor := in.Factor
		if factor <= 1 {
			factor = defaultUpgradeFactor
		}

		libs, err := resolveLibraries(ctx, gen, in.Library)
		if err != nil {
			return nil, coversOut{}, err
		}
		if in.Store && len(libs) != 1 {
			return nil, coversOut{}, errors.New("store compares one library at a time: pass library")
		}
		if in.Offset != 0 && !in.Store {
			return nil, coversOut{}, errors.New("offset only means something with store: the library-wide checks read every cover in one call")
		}
		// a store the server lacks, or a library whose own cannot look an
		// asin up, is refused before the library-wide sweep, not after
		// reading every cover in it
		if in.Store {
			if err := prov.checkProviders(ctx, gen, in.Providers, true); err != nil {
				return nil, coversOut{}, err
			}
			if err := prov.lookupRefusal(in.Providers, &libs[0]); err != nil {
				return nil, coversOut{}, err
			}
		}

		out := coversOut{Findings: []coverRow{}}
		// the library-wide checks answer the same at every offset, so a
		// later store window leaves them to the first rather than repeating
		// them
		offset := max(in.Offset, 0)
		if !in.Store || offset == 0 {
			local := coverLocalScope{Tolerance: tolerance, MinPixels: minPixels, Banner: in.Banner, Limit: limit}
			for i := range libs {
				if err := sweepCoverLocal(ctx, gen, libs[i].Id, local, &out); err != nil {
					return nil, coversOut{}, err
				}
			}
		}
		if in.Store {
			scope := coverStoreScope{Providers: in.Providers, Factor: factor, Tolerance: tolerance, Limit: min(limit, coverPageMax), Offset: offset}
			more, err := sweepCoverStore(ctx, gen, prov, &libs[0], scope, &out)
			if err != nil {
				return nil, coversOut{}, err
			}
			if more {
				out.NextOffset = offset + out.Store
			}
			if offset > 0 {
				out.Scanned = out.Store
			}
		}

		return nil, out, nil
	})

	type upgradeIn struct {
		Items      []string `json:"items"                 jsonschema:"the books to upgrade, by id or exact title"`
		Library    string   `json:"library,omitempty"     jsonschema:"library name or id, for resolving titles"`
		Providers  []string `json:"providers,omitempty"   jsonschema:"where to look the asins up, in order, default the server's --providers, else the library's provider, which must then be an Audible store"`
		Factor     float64  `json:"factor,omitempty"      jsonschema:"how much wider the store's cover must be to replace the current one, default 1.5; a book with no cover takes any"`
		AnyPicture bool     `json:"any_picture,omitempty" jsonschema:"replace the cover even when the store's is a different picture; off by default so a curated cover is not swapped for another edition's art"`
		Square     bool     `json:"square,omitempty"      jsonschema:"take the store's cover whenever the current one is not square (a jacket scan), whatever the picture and size: audiobook art is square by convention"`
		Tolerance  float64  `json:"tolerance,omitempty"   jsonschema:"with square: how far from square is still square, default 0.1"`
		Confirm    bool     `json:"confirm,omitempty"     jsonschema:"true to set the covers; without it nothing changes and each row says what would happen"`
	}
	type upgradeRow struct {
		ID       string `json:"id"`
		Title    string `json:"title"`
		Action   string `json:"action"                jsonschema:"upgraded: the store's cover was set; would_upgrade: a confirmed call sets it; kept_size: the store's is not enough bigger; kept_picture: the store's is another picture, pass any_picture to take it; kept_banner: the store's copy wears the 'Only from Audible' ribbon and the current cover does not, so it is not taken; no_asin: the book is not matched; not_found: no store has the asin or its record has no cover; failed: the book could not be checked or set, error says why, and the batch stopped there"`
		Width    int    `json:"width,omitempty"       jsonschema:"the cover before"`
		StoreW   int    `json:"store_width,omitempty"`
		StoreURL string `json:"store_url,omitempty"`
		FoundIn  string `json:"found_in,omitempty"`
		Distance string `json:"distance,omitempty"`
		Error    string `json:"error,omitempty"       jsonschema:"failed only: what went wrong"`
	}
	type upgradeOut struct {
		Upgraded int          `json:"upgraded"`
		Rows     []upgradeRow `json:"items"`
		NotTried []string     `json:"not_tried,omitempty" jsonschema:"the books after a failed one, as they were passed: not looked at, to pass again once the failure is dealt with"`
	}
	add(r, writeTool, &mcp.Tool{
		Name: "item_cover_upgrade",
		Description: "Replace a matched book's cover with its store's full-size one when that is bigger: the asin is looked up, the store's cover fetched at full size and compared, and set if it is at least factor times as wide and the same picture by perceptual hash (any_picture takes it regardless; square takes it whenever the current cover is not square). A book with no cover, or whose cover file is gone, takes the store's. " +
			"A store copy wearing the 'Only from Audible' ribbon is never put over a cover that does not wear one. " +
			"Takes the rows audit_covers reports as upgrade or ratio, or any list of books. A failure part way through a batch stops it and is reported as a failed row after the books already done, with the rest under not_tried. Without confirm nothing changes and each row says what would happen. Changes server state.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in upgradeIn) (*mcp.CallToolResult, upgradeOut, error) {
		if len(in.Items) == 0 {
			return nil, upgradeOut{}, errors.New("at least one item is required")
		}
		factor := in.Factor
		if factor <= 1 {
			factor = defaultUpgradeFactor
		}
		tolerance := in.Tolerance
		if tolerance <= 0 {
			tolerance = defaultCoverTolerance
		}
		if err := prov.checkProviders(ctx, gen, in.Providers, true); err != nil {
			return nil, upgradeOut{}, err
		}
		// a named library is refused before any book; without one each book's
		// own is, when it is looked up
		if in.Library != "" {
			lib, err := resolveLibrary(ctx, gen, in.Library)
			if err != nil {
				return nil, upgradeOut{}, err
			}
			if err := prov.lookupRefusal(in.Providers, lib); err != nil {
				return nil, upgradeOut{}, err
			}
		}
		upgrade := func(ref string, row *upgradeRow) error {
			whole, err := resolveItemToChange(ctx, gen, in.Library, ref)
			if err != nil {
				return err
			}
			it := new(whole.Minified())
			row.ID, row.Title = string(it.Id), it.Title()
			if it.IsPodcast() || strings.TrimSpace(it.Media.Metadata.Asin) == "" {
				row.Action = "no_asin"
				return nil
			}
			lib, err := resolveLibrary(ctx, gen, string(it.LibraryId))
			if err != nil {
				return err
			}
			if err := prov.lookupRefusal(in.Providers, lib); err != nil {
				return err
			}
			sc, err := storeCoverFor(ctx, gen, it, prov.providerOrder(it.Media.Tags, prov.providersFor(in.Providers, lib.Provider)))
			if err != nil {
				return err
			}
			if sc == nil {
				row.Action = "not_found"
				return nil
			}
			row.StoreW, row.StoreURL, row.FoundIn = sc.Width, sc.URL, sc.FoundIn
			w, h, err := 0, 0, errNoCover
			if it.HasCover() {
				w, h, err = coverSize(ctx, gen, it.Id)
				switch {
				case err == nil:
					row.Width = w
				// a size unknown only for a format Go cannot read (webp): the
				// picture is still compared. Anything else leaves the size
				// unknown for the wrong reason, and a write must not follow
				case !errors.Is(err, errNoCover) && !errors.Is(err, errCoverUnreadable):
					return fmt.Errorf("the size of %s's cover: %w", it.Title(), err)
				}
			}
			// a cover the listing names whose file is gone is no cover at all
			if !errors.Is(err, errNoCover) {
				have, err := libraryCoverImage(ctx, gen, it.Id)
				if err != nil {
					return fmt.Errorf("cover of %s: %w", it.Title(), err)
				}
				hash := hashImage(have)
				_, ribboned := findAudibleBanner(have)
				notSquare := w > 0 && h > 0 && math.Abs(float64(w)/float64(h)-1) > tolerance
				p, d := hash.distance(sc.Hash)
				row.Distance = fmt.Sprintf("phash %d, dhash %d", p, d)
				same := hash.samePicture(sc.Hash)
				switch {
				case sc.Banner && !ribboned:
					row.Action = "kept_banner"
				case in.Square && notSquare:
					// a jacket scan: the store's square art wins whatever the picture or size
				case !same && in.AnyPicture:
					// another picture, asked for: size does not come into it
				case !same:
					row.Action = "kept_picture"
				case row.Width > 0 && float64(sc.Width) < float64(row.Width)*factor:
					row.Action = "kept_size" // the same picture, and not enough bigger to be worth the swap
				}
				if row.Action != "" {
					return nil
				}
			}
			if !in.Confirm {
				row.Action = "would_upgrade"
				return nil
			}
			if err := coverFromURL(ctx, gen, it.Id, sc.URL); err != nil {
				return fmt.Errorf("setting cover of %s: %w", it.Title(), err)
			}
			row.Action = "upgraded"
			return nil
		}

		out := upgradeOut{Rows: make([]upgradeRow, 0, len(in.Items))}
		for i, ref := range in.Items {
			var row upgradeRow
			if err := upgrade(ref, &row); err != nil {
				if len(out.Rows) == 0 {
					return nil, upgradeOut{}, err // nothing done yet: the error is the whole answer
				}
				// covers already set stay set: say which, what failed, and
				// what was never tried, rather than only the failure
				if row.ID == "" {
					row.Title = ref
				}
				row.Action, row.Error = "failed", err.Error()
				out.Rows = append(out.Rows, row)
				out.NotTried = in.Items[i+1:]
				return nil, out, nil
			}
			if row.Action == "upgraded" {
				out.Upgraded++
			}
			out.Rows = append(out.Rows, row)
		}

		return nil, out, nil
	})
}
