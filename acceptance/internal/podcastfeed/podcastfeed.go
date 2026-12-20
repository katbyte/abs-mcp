// Package podcastfeed is a made-up podcast the live suites subscribe to: its feed, cover and episodes, and the iTunes search that finds it, all
// answered through the provider proxy. Every name and word in it is invented, so no real show's notes are kept in the repository.
package podcastfeed

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/katbyte/go-kt/test/replayproxy"
)

const (
	// Host serves the show, a .test name no real server has.
	Host = "podcasts.zzyzx.test"
	// URL is the show's feed.
	URL = "https://" + Host + "/tapes/feed.xml"
	// Title is the show's name, which the iTunes search finds it by.
	Title = "The Zzyzx Tapes"
	// Author is the show's host.
	Author = "Dana Quill"
)

var (
	// one second of silence: ffmpeg -f lavfi -i anullsrc=r=8000:cl=mono -t 1 -c:a libmp3lame -b:a 8k -map_metadata -1 -id3v2_version 0
	//go:embed silent.mp3
	silence []byte

	// 2x2 grey: ffmpeg -f lavfi -i color=c=gray:s=2x2 -frames:v 1 -bitexact
	//go:embed cover.jpg
	cover []byte
)

// episode is one of the show's episodes, which the feed lists newest first.
type episode struct {
	number             int
	title, description string
	published          string
}

var episodes = []episode{
	{3, "Salt Flats at Noon", "Three friends drive out to a dry lake and argue about where the road went.", "Wed, 03 Jun 2026 09:00:00 +0000"},
	{2, "The Gas Station Clock", "A clock that runs backwards, and the man who swears it keeps better time.", "Wed, 27 May 2026 09:00:00 +0000"},
	{1, "Arrival", "Why anyone would make a show about a town with nobody in it.", "Wed, 20 May 2026 09:00:00 +0000"},
}

// Serve has p answer for the show, and for iTunes' search, for as long as p runs.
func Serve(p *replayproxy.Proxy) {
	p.Serve(Host, http.HandlerFunc(show))
	p.Serve("itunes.apple.com/search", http.HandlerFunc(search))
}

func show(w http.ResponseWriter, r *http.Request) {
	switch p := r.URL.Path; {
	case p == "/tapes/feed.xml":
		w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
		_, _ = w.Write([]byte(feed()))
	case p == "/tapes/cover.jpg":
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(cover)
	case strings.HasPrefix(p, "/tapes/audio/") && strings.HasSuffix(p, ".mp3"):
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write(silence)
	default:
		http.NotFound(w, r)
	}
}

// feed is the show's RSS, with the fields Audiobookshelf reads from a real one.
func feed() string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<rss version="2.0" xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd"><channel>`)
	fmt.Fprintf(&b, `<title>%s</title><link>https://%s/tapes/</link><description>A made-up show about a made-up desert town.</description><language>en</language>`, Title, Host)
	fmt.Fprintf(&b, `<itunes:author>%s</itunes:author><itunes:type>episodic</itunes:type><itunes:explicit>false</itunes:explicit><itunes:image href="https://%s/tapes/cover.jpg"/><itunes:category text="Fiction"/>`, Author, Host)
	for _, e := range episodes {
		fmt.Fprintf(&b, `<item><title>%s</title><description>%s</description><pubDate>%s</pubDate><guid isPermaLink="false">zzyzx-tapes-%d</guid>`, e.title, e.description, e.published, e.number)
		fmt.Fprintf(&b, `<enclosure url="https://%s/tapes/audio/%d.mp3" length="%d" type="audio/mpeg"/><itunes:episode>%d</itunes:episode><itunes:season>1</itunes:season><itunes:episodeType>full</itunes:episodeType><itunes:duration>1</itunes:duration></item>`, Host, e.number, len(silence), e.number)
	}
	b.WriteString(`</channel></rss>`)

	return b.String()
}

// search answers an iTunes search the way the store does: the show for a podcast search naming it, and nothing for anything else.
func search(w http.ResponseWriter, r *http.Request) {
	results := []map[string]any{}
	q := r.URL.Query()
	if term := strings.ToLower(q.Get("term")); q.Get("media") == "podcast" && term != "" && strings.Contains(strings.ToLower(Title), term) {
		art := "https://" + Host + "/tapes/cover.jpg"
		results = append(results, map[string]any{
			"wrapperType":            "track",
			"kind":                   "podcast",
			"collectionId":           1000000001,
			"trackId":                1000000001,
			"artistName":             Author,
			"collectionName":         Title,
			"trackName":              Title,
			"feedUrl":                URL,
			"collectionViewUrl":      "https://" + Host + "/tapes/",
			"trackViewUrl":           "https://" + Host + "/tapes/",
			"artworkUrl30":           art,
			"artworkUrl60":           art,
			"artworkUrl100":          art,
			"artworkUrl600":          art,
			"releaseDate":            "2026-06-03T09:00:00Z",
			"trackCount":             len(episodes),
			"country":                "USA",
			"primaryGenreName":       "Fiction",
			"genres":                 []string{"Fiction", "Podcasts"},
			"trackExplicitness":      "notExplicit",
			"collectionExplicitness": "notExplicit",
			"contentAdvisoryRating":  "Clean",
		})
	}

	w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
	_ = json.NewEncoder(w).Encode(map[string]any{"resultCount": len(results), "results": results})
}
