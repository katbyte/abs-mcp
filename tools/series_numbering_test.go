package tools

import (
	"testing"
)

func TestNumberingPadding(t *testing.T) {
	t.Parallel()

	c := newNumberingCollector()
	// #1, #02, #3: three books, so no leading zero, and the "02" is reported
	c.add(numbered("d1", "Darksword/Forging the Darksword", "Darksword", "1"))
	c.add(numbered("d2", "Darksword/Doom of the Darksword", "Darksword", "02"))
	c.add(numbered("d3", "Darksword/Triumph of the Darksword", "Darksword", "3"))
	// twelve books: two digits, so the bare "9" and "2.5" are reported and "02.5" is fine
	for _, seq := range []string{"01", "02", "03", "9", "10", "11", "12", "2.5", "02.5"} {
		c.add(numbered("w"+seq, "Wheel/"+seq, "The Wheel of Time", seq))
	}
	// a number that is not a number is left alone
	c.add(numbered("p", "Wheel/Prequel", "The Wheel of Time", "Prequel"))

	got := map[string]string{}
	for _, f := range c.findings() {
		if f.Problem == "padding" {
			got[f.ID] = f.Suggest
		}
	}
	want := map[string]string{
		"d2":   "Darksword #2",
		"w9":   "The Wheel of Time #09",
		"w2.5": "The Wheel of Time #02.5",
	}
	for id, s := range want {
		if got[id] != s {
			t.Errorf("%s: suggest %q, want %q", id, got[id], s)
		}
		delete(got, id)
	}
	for id, s := range got {
		t.Errorf("%s reported as padding (%s), should not be", id, s)
	}

	if w := c.padWidth(seriesKey("Darksword")); w != 1 {
		t.Errorf("Darksword width %d, want 1", w)
	}
	if w := c.padWidth(seriesKey("The Wheel of Time")); w != 2 {
		t.Errorf("Wheel of Time width %d, want 2", w)
	}
	if s := c.styleNumber(seriesKey("The Wheel of Time"), "0.5"); s != "00.5" {
		t.Errorf("styleNumber(0.5) = %q, want 00.5", s)
	}
}

// "Author/Series/01 - Title" is the other common layout: the folder the book sits in is the series, not the whole path above it.
func TestNumberingReadsANestedSeriesFolder(t *testing.T) {
	t.Parallel()

	c := newNumberingCollector()
	c.add(numbered("a", "Brandon Sanderson/Mistborn/01 - The Final Empire", "Mistborn", "3"))
	got := c.findings()
	if len(got) != 1 || got[0].Problem != "folder_disagrees" || got[0].Suggest != "Mistborn #1" {
		t.Errorf("findings = %+v, want the folder's #1 against the series' #3", got)
	}
	for in, want := range map[string]string{
		"Brandon Sanderson/Mistborn/01 - The Final Empire": "Mistborn",
		"Mistborn/01 - The Final Empire":                   "Mistborn",
		"Discworld - 09 - Eric.m4b":                        "",
	} {
		if got := parentFolder(in); got != want {
			t.Errorf("parentFolder(%q) = %q, want %q", in, got, want)
		}
	}
}

// "Siege of Terra, Book 7 - Echoes of Eternity" sat in no series beside books of "Siege of Terra: The Horus Heresy" in folders written the same way,
// and nothing was reported: the folder names the series without its subtitle.
func TestNumberingReadsAFolderNamingTheSeriesWithoutItsSubtitle(t *testing.T) {
	t.Parallel()

	c := newNumberingCollector()
	c.add(numbered("s1", "Warhammer 40k - Siege of Terra/Siege of Terra, Book 1 - Solar War", "Siege of Terra: The Horus Heresy", "1"))
	c.add(numbered("s2", "Warhammer 40k - Siege of Terra/Siege of Terra, Book 2 - The Lost and the Damned", "Siege of Terra: The Horus Heresy", "3"))
	unlinked := numbered("s7", "Warhammer 40k - Siege of Terra/Siege of Terra, Book 7 - Echoes of Eternity", "", "")
	unlinked.Media.Metadata.Series = nil
	c.add(unlinked)

	// two series open with Discworld, so a folder saying Discworld alone names neither
	c.add(numbered("w", "Terry Pratchett/Discworld: Witches - 1 - Equal Rites", "Discworld: Witches", "1"))
	c.add(numbered("d", "Terry Pratchett/Discworld: Death - 1 - Mort", "Discworld: Death", "1"))
	loose := numbered("x", "Terry Pratchett/Discworld, Book 2 - The Light Fantastic", "", "")
	loose.Media.Metadata.Series = nil
	c.add(loose)

	got := map[string]string{}
	for _, f := range c.findings() {
		got[f.ID] = f.Problem + " " + f.Suggest
	}
	want := map[string]string{
		"s2": "folder_disagrees Siege of Terra: The Horus Heresy #2",
		"s7": "unlinked Siege of Terra: The Horus Heresy #7",
	}
	for id, s := range want {
		if got[id] != s {
			t.Errorf("%s: %q, want %q", id, got[id], s)
		}
		delete(got, id)
	}
	for id, s := range got {
		t.Errorf("%s reported (%s), should not be", id, s)
	}
}

func TestSeriesKeySetsAsideArticleAndWord(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"The Belgariad", "Belgariad", "The Belgariad Series", "belgariad series", "Belgariad  Series"} {
		if got := seriesKey(name); got != "belgariad" {
			t.Errorf("seriesKey(%q) = %q", name, got)
		}
	}
	if seriesKey("Series") == "" || seriesKey("The Series") != seriesKey("Series") {
		t.Errorf("a series called Series is still something: %q %q", seriesKey("Series"), seriesKey("The Series"))
	}

	if a, b := seriesKey("Siege of Terra: The Horus Heresy"), seriesKey("Siege of Terra: Horus Heresy"); a != b {
		t.Errorf("a The after the colon is set aside too: %q %q", a, b)
	}
	if a, b := seriesKey("Siege of Terra: Theory"), seriesKey("Siege of Terra: ory"); a == b {
		t.Errorf("only the word The is set aside: %q %q", a, b)
	}
}
