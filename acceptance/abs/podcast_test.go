//go:build acceptance

package abs_test

import (
	"testing"
	"time"

	"github.com/katbyte/abs-mcp/sdk/abs"
	pclient "github.com/katbyte/pandorest/client"
)

// The episode endpoints have no book equivalent: a podcast is one item whose
// episodes are nested inside it, addressed by their own ids.
func TestEpisodeMethods(t *testing.T) {
	ctx := skipUnlessLive(t)
	id := podcastLibrary(t)

	shows := firstItems(ctx, id, 10)
	if len(shows) == 0 {
		t.Fatal("no podcasts scanned")
	}
	show := whole(ctx, shows[0].Id)
	if len(show.Media.Episodes) == 0 {
		t.Fatalf("%s has no episodes in the whole item", show.Title())
	}
	episode := show.Media.Episodes[0]

	// the update answers with the show, so the episode is read back on its own
	if err := errorOf(client.PodcastUpdateEpisode(ctx, show.Id, episode.Id, abs.EpisodeUpdate{Title: "SDK Episode"})); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = errorOf(client.PodcastUpdateEpisode(afterwards(t), show.Id, episode.Id, abs.EpisodeUpdate{Title: episode.Title}))
	})
	if after := must(client.PodcastGetEpisode(ctx, show.Id, episode.Id)); after.Title != "SDK Episode" {
		t.Errorf("after update title = %q, want SDK Episode", after.Title)
	}
}

// Clearing a show's download queue, which is empty: the read sweep leaves it alone, since it changes what is queued.
func TestClearDownloadQueue(t *testing.T) {
	ctx := skipUnlessLive(t)
	id := podcastLibrary(t)

	shows := firstItems(ctx, id, 1)
	if len(shows) == 0 {
		t.Fatal("no podcasts scanned")
	}
	if err := errorOf(client.PodcastClearEpisodeDownloadQueue(ctx, shows[0].Id)); err != nil {
		t.Errorf("clearing the download queue: %v", err)
	}
}

// Deleting an episode is destructive, so it runs against a copy the test makes
// and then restores by rescanning: the audio file is still on disk.
func TestDeleteEpisode(t *testing.T) {
	ctx := skipUnlessLive(t)
	id := podcastLibrary(t)

	show := whole(ctx, firstItems(ctx, id, 10)[0].Id)
	if len(show.Media.Episodes) < 2 {
		t.Skip("need two episodes to delete one")
	}

	if err := errorOf(client.PodcastRemoveEpisode(ctx, show.Id, show.Media.Episodes[0].Id)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rescan(t, id, show) })

	if after := whole(ctx, show.Id); len(after.Media.Episodes) != len(show.Media.Episodes)-1 {
		t.Errorf("episodes = %d, want one fewer than %d", len(after.Media.Episodes), len(show.Media.Episodes))
	}
}

// rescan scans a library again and waits until the show holds every episode it did, as a scan answers before it runs and the tests after a
// delete read the show whole.
func rescan(t *testing.T, lib abs.LibraryID, show *abs.LibraryItemExpanded) {
	t.Helper()
	ctx := afterwards(t)

	_ = errorOf(client.LibraryScan(ctx, lib))
	for range 60 {
		if len(whole(ctx, show.Id).Media.Episodes) == len(show.Media.Episodes) {
			return
		}
		time.Sleep(time.Second)
	}
	t.Errorf("the rescan did not bring back the deleted episode of %s", show.Title())
}

// An episode plays as its show with the episode named, which a book's session leaves out.
func TestPlayEpisode(t *testing.T) {
	ctx := skipUnlessLive(t)
	id := podcastLibrary(t)

	show := whole(ctx, firstItems(ctx, id, 1)[0].Id)
	if len(show.Media.Episodes) == 0 {
		t.Fatalf("%s has no episodes", show.Title())
	}
	episode := show.Media.Episodes[0]

	session, err := pclient.Record(client.LibraryItemStartEpisodePlaybackSession(ctx, show.Id, episode.Id, abs.LibraryItemStartEpisodePlaybackSessionRequest{ForceDirectPlay: new(true), MediaPlayer: "sdk"}))
	if err != nil {
		t.Fatalf("playing the episode: %v", err)
	}
	t.Cleanup(func() { _ = errorOf(client.SessionClose(afterwards(t), session.Id, abs.SessionCloseRequest{})) })
	if session.LibraryItemId != show.Id || session.EpisodeId != string(episode.Id) {
		t.Errorf("the session plays %s episode %q, want %s episode %s", session.LibraryItemId, session.EpisodeId, show.Id, episode.Id)
	}
}

// A playlist of episodes names each by its show and its own id, and takes one out by both. A playlist left empty is deleted, so it holds two.
func TestPlaylistOfEpisodes(t *testing.T) {
	ctx := skipUnlessLive(t)
	id := podcastLibrary(t)

	show := whole(ctx, firstItems(ctx, id, 1)[0].Id)
	if len(show.Media.Episodes) < 2 {
		t.Skip("need two episodes for a playlist that outlives taking one out")
	}
	first, second := show.Media.Episodes[0], show.Media.Episodes[1]

	both := []abs.PlaylistEntry{{LibraryItemId: show.Id, EpisodeId: first.Id}, {LibraryItemId: show.Id, EpisodeId: second.Id}}
	pl := must(client.PlaylistCreate(ctx, abs.PlaylistCreateRequest{LibraryId: id, Name: "SDK Episodes", Items: both}))
	t.Cleanup(func() { _ = errorOf(client.PlaylistDelete(afterwards(t), pl.Id)) })
	if len(pl.Items) != 2 {
		t.Fatalf("the playlist holds %d episodes, want 2", len(pl.Items))
	}

	left := must(client.PlaylistRemoveItem(ctx, pl.Id, show.Id, first.Id)).Items
	if len(left) != 1 || left[0].EpisodeId != second.Id {
		t.Errorf("after taking out the first episode the playlist holds %+v, want the second alone", left)
	}
}

// The batch calls name each episode by its show and its own id: two are got in the order asked, one is changed, and both download as a zip.
func TestEpisodeBatch(t *testing.T) {
	ctx := skipUnlessLive(t)
	id := podcastLibrary(t)

	show := whole(ctx, firstItems(ctx, id, 1)[0].Id)
	if len(show.Media.Episodes) < 2 {
		t.Fatalf("%s has %d episodes, want two to get at once", show.Title(), len(show.Media.Episodes))
	}
	first, second := show.Media.Episodes[0], show.Media.Episodes[1]
	both := []abs.EpisodeRef{{LibraryItemId: show.Id, EpisodeId: first.Id}, {LibraryItemId: show.Id, EpisodeId: second.Id}}

	got := must(client.PodcastBatchGetEpisodes(ctx, abs.PodcastBatchGetEpisodesRequest{Episodes: both})).Episodes
	if len(got) != 2 || got[0].Id != first.Id || got[1].Id != second.Id {
		t.Errorf("got %d episodes, want %s then %s", len(got), first.Id, second.Id)
	}

	changed := must(client.PodcastBatchUpdateEpisodes(ctx, []abs.EpisodeChange{{LibraryItemId: show.Id, EpisodeId: first.Id, Payload: &abs.EpisodeUpdate{Title: "SDK Batch"}}}))
	t.Cleanup(func() {
		_ = errorOf(client.PodcastUpdateEpisode(afterwards(t), show.Id, first.Id, abs.EpisodeUpdate{Title: first.Title}))
	})
	if !changed.Success || changed.Updates != 1 {
		t.Errorf("the update answered %+v, want one episode changed", changed)
	}
	if after := must(client.PodcastGetEpisode(ctx, show.Id, first.Id)); after.Title != "SDK Batch" {
		t.Errorf("after the batch update title = %q, want SDK Batch", after.Title)
	}

	zip, err := client.PodcastBatchDownloadEpisodes(ctx, abs.PodcastBatchDownloadEpisodesRequest{Episodes: both})
	if err != nil {
		t.Fatalf("downloading the episodes: %v", err)
	}
	body, err := zip.Bytes(1 << 30)
	if err != nil {
		t.Fatal(err)
	}
	if len(body) < 2 || body[0] != 'P' || body[1] != 'K' {
		t.Errorf("the download does not start with a zip header: %q", body[:min(len(body), 4)])
	}
}

// Deleting episodes in a batch leaves their files unless hard is asked for, so a rescan brings them back.
func TestEpisodeBatchDelete(t *testing.T) {
	ctx := skipUnlessLive(t)
	id := podcastLibrary(t)

	show := whole(ctx, firstItems(ctx, id, 1)[0].Id)
	if len(show.Media.Episodes) < 2 {
		t.Fatalf("%s has %d episodes, want two so one is left", show.Title(), len(show.Media.Episodes))
	}

	gone := must(client.PodcastBatchDeleteEpisodes(ctx, abs.PodcastBatchDeleteEpisodesRequest{Episodes: []abs.EpisodeRef{{LibraryItemId: show.Id, EpisodeId: show.Media.Episodes[0].Id}}}))
	t.Cleanup(func() { rescan(t, id, show) })
	if !gone.Success || gone.Removed != 1 {
		t.Errorf("the delete answered %+v, want one episode removed", gone)
	}

	if after := whole(ctx, show.Id); len(after.Media.Episodes) != len(show.Media.Episodes)-1 {
		t.Errorf("episodes = %d, want one fewer than %d", len(after.Media.Episodes), len(show.Media.Episodes))
	}
}
