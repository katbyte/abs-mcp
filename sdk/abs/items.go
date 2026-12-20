package abs

import (
	"cmp"
	"strings"
)

// This file is written by hand, beside the generated ones: small readings of a library and its items, the item's for every form the server
// sends one in.

// IsPodcast is whether the library holds podcasts rather than books.
func (l Library) IsPodcast() bool { return l.MediaType == "podcast" }

// Title is the book's or podcast's title, empty when the server sent no metadata.
func (i LibraryItemMinified) Title() string {
	if i.Media == nil || i.Media.Metadata == nil {
		return ""
	}

	return i.Media.Metadata.Title
}

// Title is the book's or podcast's title, empty when the server sent no metadata.
func (i LibraryItemExpanded) Title() string {
	if i.Media == nil || i.Media.Metadata == nil {
		return ""
	}

	return i.Media.Metadata.Title
}

// IsPodcast is whether the item is a podcast rather than a book.
func (i LibraryItemMinified) IsPodcast() bool { return i.MediaType == "podcast" }

// IsPodcast is whether the item is a podcast rather than a book.
func (i LibraryItemExpanded) IsPodcast() bool { return i.MediaType == "podcast" }

// HasCover is whether the item has a cover image.
func (i LibraryItemMinified) HasCover() bool { return i.Media != nil && i.Media.CoverPath != "" }

// SizeBytes is the item's size on disk: the item's own, or its media's when the server sent only that.
func (i LibraryItemMinified) SizeBytes() int64 {
	if i.Size > 0 || i.Media == nil {
		return int64(i.Size)
	}

	return int64(i.Media.Size)
}

// AuthorDisplay is the author as one line: a book's authors, or a podcast's author.
func (m LibraryItemMinifiedMediaMetadata) AuthorDisplay() string {
	return cmp.Or(m.AuthorName, m.Author)
}

// NarratorDisplay is a book's narrators as one line.
func (m LibraryItemMinifiedMediaMetadata) NarratorDisplay() string { return m.NarratorName }

// SeriesDisplay is a book's series, each as its name and, when it has one, its number in the series: "Discworld #3".
func (m LibraryItemMinifiedMediaMetadata) SeriesDisplay() []string {
	if m.Series != nil {
		return []string{seriesLine(m.Series.Name, m.Series.Sequence)}
	}
	if m.SeriesName == "" {
		return nil
	}

	return strings.Split(m.SeriesName, ", ")
}

// AuthorDisplay is the author as one line: a book's authors, or a podcast's author.
func (m LibraryItemExpandedMediaMetadata) AuthorDisplay() string {
	if m.AuthorName != "" || len(m.Authors) == 0 {
		return cmp.Or(m.AuthorName, m.Author)
	}

	names := make([]string, 0, len(m.Authors))
	for _, a := range m.Authors {
		names = append(names, a.Name)
	}

	return strings.Join(names, ", ")
}

// NarratorDisplay is a book's narrators as one line.
func (m LibraryItemExpandedMediaMetadata) NarratorDisplay() string {
	return cmp.Or(m.NarratorName, strings.Join(m.Narrators, ", "))
}

// AuthorDisplay is the author as one line: a book's authors, or a podcast's author.
func (m MediaMetadata) AuthorDisplay() string {
	if len(m.Authors) == 0 {
		return m.Author
	}

	return LibraryItemExpandedMediaMetadata{Authors: m.Authors}.AuthorDisplay()
}

// SeriesDisplay is a book's series, each as its name and, when it has one, its number in the series: "Discworld #3".
func (m LibraryItemExpandedMediaMetadata) SeriesDisplay() []string {
	if len(m.Series) == 0 {
		return LibraryItemMinifiedMediaMetadata{SeriesName: m.SeriesName}.SeriesDisplay()
	}

	out := make([]string, 0, len(m.Series))
	for _, s := range m.Series {
		out = append(out, seriesLine(s.Name, s.Sequence))
	}

	return out
}

func seriesLine(name, sequence string) string {
	if sequence == "" {
		return name
	}

	return name + " #" + sequence
}

// Minified is the item as a library's list sends it: the list's own additions, the series it was filtered by and the collapsed series, are not
// here. An item with no media, or no metadata, has empty ones, so a caller can read its title without asking first.
func (i LibraryItemExpanded) Minified() LibraryItemMinified {
	out := i.ToLibraryItemMinified()
	if out.Media == nil {
		out.Media = &LibraryItemMinifiedMedia{}
	}
	if out.Media.Metadata == nil {
		out.Media.Metadata = &LibraryItemMinifiedMediaMetadata{}
	}

	return out
}
