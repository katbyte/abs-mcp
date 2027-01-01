package tools

import (
	"regexp"
	"slices"
	"strings"
)

// The titles section of audit_series: a title that is really the series. Twenty-four Harry Hole books came in as "Harry Hole 1 (Sean Barrett)" and
// "The Bat - Harry Hole Series, Book 1", Ann Bannon's as "Beebo Brinker" five times over, and audit_path let every one through, because a folder
// called "Harry Hole - 01 - The Bat" does name "Harry Hole 1" when the whole folder is allowed as a name (which "Spice and Wolf, Vol. 4" needs). The
// series a book is linked to is the tell: a title that is the series name with a number, or carries the series name and a number inside it, is not
// the title. The folder's own title segment, "The Bat", is the collector's record of what is, so only the "Series - 03 - Title" layout is judged, and
// "Series 3 - Title" where the series is a real one, and the segment is the suggestion. No provider is asked.

type titleFinding struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Path    string `json:"path"`
	Series  string `json:"series"`
	Problem string `json:"problem" jsonschema:"series_as_title: the title is the series name, with or without a number ('Harry Hole 1', 'Beebo Brinker' on Odd Girl Out); series_in_title: the title carries the series name and a number beside the real one ('The Bat - Harry Hole Series, Book 1', 'Bright Falls 03 - Iris Kelly Doesn't Date')"`
	Suggest string `json:"suggest" jsonschema:"the title the folder carries, for item_edit title="`
}

// seriesMarkerWords are what sits between a series name and its number in a title: "Harry Hole Series, Book 1", "Jumper Series Bk 1", "Vol. 4", "#2".
// Applied to normalized text, where punctuation is already gone.
const seriesMarkerWords = `(?:\s+series)?\s*(?:book|bk|vol|volume|no|part|number)?\s*\d+(?:\s\d+)?`

// seriesShapes are the patterns of each series name a sweep has met, made once: a library holds a few hundred series over thousands of books, and
// making them again for every book was most of what the title check cost.
type seriesShapes map[string]seriesShape

// seriesShape is a title that is a series name, with or without a number (whole), and one that carries the name and a number (within).
type seriesShape struct{ whole, within *regexp.Regexp }

// of is the shape of a normalized series name.
func (s seriesShapes) of(name string) seriesShape {
	if shape, ok := s[name]; ok {
		return shape
	}

	q := regexp.QuoteMeta(name)
	shape := seriesShape{
		whole:  regexp.MustCompile(`^` + q + `(?:` + seriesMarkerWords + `)?$`),
		within: regexp.MustCompile(`(?:^|\s)` + q + seriesMarkerWords + `(?:\s|$)`),
	}
	s[name] = shape

	return shape
}

// seriesShapedTitle says how a title is shaped like its series, or "" when it is not. Both are compared normalized, the title without its
// parentheticals (and with them, for a series written in brackets), and the series with and without a leading "The".
func seriesShapedTitle(title string, seriesNames []string, shapes seriesShapes) string {
	t, raw := norm(pathStrip(title)), norm(title) // "[Jumper, #2.5]" is a bracket the strip would take
	if t == "" {
		return ""
	}
	for _, s := range seriesNames {
		ns := strings.TrimSuffix(norm(s), " series")
		if ns == "" {
			continue
		}
		for _, name := range []string{ns, strings.TrimPrefix(ns, "the ")} {
			if name == "" {
				continue
			}
			shape := shapes.of(name)
			if shape.whole.MatchString(t) {
				return "series_as_title"
			}
			if shape.within.MatchString(t) || shape.within.MatchString(raw) {
				return "series_in_title"
			}
		}
	}
	return ""
}

// folderTitle is the title segment of a "Series - 03 - Title" folder, or "". With placed, a "Series 3 - Title" folder is read too: for the caller to
// ask only where the series is a real one, as "Catch 22 - Joseph Heller" is a title and its author.
func folderTitle(relPath string, placed bool) string {
	folder := relPath
	if i := strings.LastIndex(folder, "/"); i >= 0 {
		folder = folder[i+1:]
	}
	m := folderMarker.FindStringIndex(folder)
	// not "Spice and Wolf, Vol. 4 - Title", whose book is rightly titled by its volume
	if m == nil && placed && !folderComma.MatchString(folder) && !folderLead.MatchString(folder) && !folderVolume.MatchString(folder) {
		m = folderPlaced.FindStringIndex(folder)
	}
	if m == nil {
		return ""
	}
	return strings.TrimSpace(pathStrip(folder[m[1]:]))
}

// titleFindings runs the title check over what the numbering sweep gathered.
func (c *numberingCollector) titleFindings() []titleFinding {
	var out []titleFinding
	shapes := seriesShapes{}
	// the books whose folders name a series no book is in yet, side by side
	fresh := map[string]bool{}
	for _, books := range c.newSeries() {
		for _, b := range books {
			fresh[b.it.ID] = true
		}
	}

	for _, it := range c.items {
		folderSeries, _ := folderNumber(it.RelPath)
		_, known := c.names[c.folderSeriesKey(folderSeries)]
		suggest := folderTitle(it.RelPath, folderSeries != "" && (known || fresh[it.ID]))
		if suggest == "" || pathWords(suggest) == pathWords(it.Title) {
			continue
		}
		names := make([]string, 0, len(it.Series)+1)
		for _, s := range it.Series {
			names = append(names, s.Name)
		}
		if folderSeries != "" {
			names = append(names, folderSeries)
		}
		problem := seriesShapedTitle(it.Title, names, shapes)
		if problem == "" || len(names) == 0 {
			continue
		}
		series := names[len(names)-1] // the folder's, when the book is in no series
		if len(it.Series) > 0 {
			series = it.Series[0].Name
		}
		out = append(out, titleFinding{ID: it.ID, Title: it.Title, Path: it.RelPath, Series: series, Problem: problem, Suggest: suggest})
	}
	slices.SortFunc(out, func(a, b titleFinding) int {
		if a.Problem != b.Problem {
			return strings.Compare(a.Problem, b.Problem)
		}
		if a.Path != b.Path {
			return strings.Compare(a.Path, b.Path)
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}
