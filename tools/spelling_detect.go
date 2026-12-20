package tools

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	ktspelling "github.com/katbyte/go-kt/spelling"
)

// The detectors behind audit_spelling beyond "same key, different spelling".
// Every one of them was found by hand first, reading a narrator list of four
// hundred names: "Narrator..........Sean Barrett" beside "Sean Barrett", a
// "Fajer Al" cut off from "Fajer Al-Kaisi", "Peter Whickam" a letter away from
// "Peter Wickham", two names in one field, and a "Ph.D." left behind by a
// split on the comma. Detection is code; these make it so.

// nameFields hold people or organisations, where a value is a name and the
// truncation and initials checks make sense (they do not for a genre).
var nameFields = map[string]bool{"narrators": true, "authors": true, "publishers": true, "series": true}

// personFields hold people, where importers leave "Read by" and "Ph.D." behind.
var personFields = map[string]bool{"narrators": true, "authors": true}

// nameAffixes are the leading phrases an importer glues onto a person's name,
// matched against the normalized value. Longer phrases come first so that
// "narrators" is tried before "narrator".
var nameAffixes = []string{
	"read by", "narrated by", "performed by", "performance by", "narration by",
	"introduction by", "intro by", "foreword by", "afterword by", "translated by",
	"narrators", "narrator", "translator", "featuring", "feat", "with",
}

// fragments are whole values that are not a name: a credential or a leftover
// from splitting "Jane Doe, Ph.D." on the comma.
var fragments = map[string]bool{
	"ph d": true, "phd": true, "md": true, "m d": true, "dc": true, "jr": true, "sr": true,
	"ii": true, "iii": true, "iv": true, "esq": true, "et al": true, "and": true, "others": true,
	"various": true, "unknown": true, "n a": true, "none": true, "tbd": true,
}

// nameCore strips the affixes from a normalized name and reports whether any
// were there: "narrator sean barrett" -> "sean barrett", true. A value that is
// nothing but an affix is left alone, so it surfaces as itself.
func nameCore(field, n string) (string, bool) {
	if !personFields[field] {
		return n, false
	}
	stripped := false
	for {
		again := false
		for _, a := range nameAffixes {
			if rest, ok := strings.CutPrefix(n, a+" "); ok {
				n = rest
				stripped, again = true, true
				break
			}
		}
		if !again {
			return n, stripped
		}
	}
}

// cleanName is the original spelling with its first words removed, counting
// words the way norm does, so "Narrator..........Sean Barrett" less one word
// is "Sean Barrett" with its capitals intact.
func cleanName(original string, words int) string {
	if words <= 0 {
		return strings.TrimSpace(original)
	}
	inWord, seen := false, 0
	for i, r := range original {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			if !inWord {
				inWord = true
				seen++
				if seen > words {
					return strings.TrimSpace(original[i:])
				}
			}
		case r == '_' || r == '-' || r == '.' || unicode.IsSpace(r):
			inWord = false
		}
		// anything else norm drops without breaking the word (O'Brien)
	}
	return strings.TrimSpace(original)
}

// nameShape is a normalized name as truncationOf compares it, worked out once: a sweep compares every name with every other.
type nameShape struct {
	name     string
	squeezed string // without its spaces
	words    []string
}

func nameShapeOf(name string) nameShape {
	return nameShape{name: name, squeezed: strings.ReplaceAll(name, " ", ""), words: strings.Fields(name)}
}

// truncationOf reports whether short is long cut off ("fajer al" in "fajer al
// kaisi", "full cast" in "full cast recording") or the same name without its
// middle initials ("jack evans" in "jack r b evans").
func truncationOf(short, long nameShape) bool {
	if short.name == long.name {
		return false
	}
	if len(short.squeezed) >= 6 && strings.HasPrefix(long.squeezed, short.squeezed) {
		return true
	}
	sw, lw := short.words, long.words
	if len(sw) < 2 || len(sw) >= len(lw) || sw[0] != lw[0] || sw[len(sw)-1] != lw[len(lw)-1] {
		return false
	}
	i := 0
	for _, w := range lw {
		if i < len(sw) && w == sw[i] {
			i++
		}
	}
	return i == len(sw)
}

// typoApart reports whether two normalized titles differ by a slip of the
// keyboard: one edit for anything six letters or longer, two for twelve or
// longer when they start with the same word. Letters, not bytes: a
// two-character Japanese word is six bytes long.
//
// It is what match scoring takes for the same title a typo away. The
// spelling audit asks go-kt's TypoApart, which is stricter: it does not take
// two short words one letter apart for a slip.
func typoApart(a, b string) bool {
	la, lb := utf8.RuneCountInString(a), utf8.RuneCountInString(b)
	if a == b || la < 6 || lb < 6 {
		return false
	}
	switch ktspelling.Distance(a, b, 2) {
	case 0, 1:
		return true
	case 2:
		if la < 12 || lb < 12 {
			return false
		}
		return strings.Fields(a)[0] == strings.Fields(b)[0]
	}
	return false
}

// splitValue reports whether a person field holds more than one name: "Etienne
// Mailloux/Paul Ablaze", "A & B", "A and B", "A; B". norm drops the slash and
// the ampersand, so the original is what is looked at.
func splitValue(field, original, n string) bool {
	if !personFields[field] {
		return false
	}
	return strings.ContainsAny(original, "/;&") || slices.Contains(strings.Fields(n), "and")
}

// splitParts is the names inside a split value, in order.
func splitParts(original string) []string {
	s := strings.NewReplacer("/", ";", "&", ";", " and ", ";", " And ", ";", " AND ", ";").Replace(original)
	var parts []string
	for p := range strings.SplitSeq(s, ";") {
		if p = strings.TrimSpace(p); p != "" {
			parts = append(parts, p)
		}
	}
	return parts
}

// languageBase is a language value without its region: "en-US" and "pt_BR"
// are English and Portuguese, whatever the country.
func languageBase(value string) string {
	if i := strings.IndexAny(value, "-_"); i > 0 {
		return value[:i]
	}
	return value
}

// oddLanguages is every language value gathered that is not a code or name
// this tool knows, sorted: usually a placeholder such as XXX, which needs
// looking at rather than merging.
func oddLanguages(c spellingCounts) []spelling {
	var out []spelling
	for _, spellings := range c["languages"] {
		for v, n := range spellings {
			if !knownLanguage(v) {
				out = append(out, spelling{Value: v, Items: n})
			}
		}
	}
	slices.SortFunc(out, func(a, b spelling) int { return strings.Compare(a.Value, b.Value) })
	return out
}

// dropMarkers takes the marker tags back out of what a sweep gathered (see
// markerTag), so the tag vocabulary is judged on subjects alone.
func (c spellingCounts) dropMarkers(prov providerConfig) {
	for k, spellings := range c["tags"] {
		for v := range spellings {
			if markerTag(prov, v) {
				delete(spellings, v)
			}
		}
		if len(spellings) == 0 {
			delete(c["tags"], k)
		}
	}
}
