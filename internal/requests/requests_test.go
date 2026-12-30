package requests

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/disgoorg/disgo/discord"

	"github.com/brady1408/dotamp/internal/history"
	"github.com/brady1408/dotamp/internal/library"
)

type lib struct{ library.Library }

func (lib) Search(_ context.Context, q string) (library.SearchResult, error) {
	if strings.Contains(strings.ToLower(q), "god") {
		return library.SearchResult{Tracks: []library.Track{
			{ID: "s:7", Title: "God Is a Weapon", Artist: "Falling in Reverse"},
			{ID: "s:8", Title: "God is a woman", Artist: "Ariana Grande"},
		}}, nil
	}
	return library.SearchResult{
		Tracks: []library.Track{{ID: "s:1", Title: "Heavy", Artist: "Collective Soul"}},
		Albums: []library.Album{{ID: "s:9", Title: "Dosage", Artist: "Collective Soul"}},
	}, nil
}
func (lib) Playlists(context.Context) ([]library.Playlist, error) {
	return []library.Playlist{{ID: "s:p1", Name: "Road Trip"}}, nil
}
func (lib) AlbumTracks(context.Context, string) ([]library.Track, error) {
	return []library.Track{{ID: "s:2", Album: "Dosage"}, {ID: "s:3", Album: "Dosage"}}, nil
}
func (lib) PlaylistTracks(context.Context, string) ([]library.Track, error) {
	return []library.Track{{ID: "s:4"}, {ID: "s:5"}, {ID: "s:6"}}, nil
}

func core() *Core { return New(func() library.Library { return lib{} }) }

func TestResolveKinds(t *testing.T) {
	c := core()
	c.Complete(context.Background(), "", nil)
	cases := []struct {
		what, label, refusal string
		n                    int
	}{
		{"t:s:1", "Heavy · Collective Soul", "", 1},
		{"a:s:9", "Dosage", "", 2},
		{"p:s:p1", "Road Trip", "", 3},
		{"heavy", "Heavy · Collective Soul", "", 1},
		{"ariana grande god is a woman", "God is a woman · Ariana Grande", "", 1},
		{"t:s:404", "", "That choice expired; search again", 0},
	}
	for _, k := range cases {
		ts, label, refusal := c.Resolve(context.Background(), k.what)
		if len(ts) != k.n || label != k.label || refusal != k.refusal {
			t.Fatalf("%q → %d %q %q", k.what, len(ts), label, refusal)
		}
	}
	if !c.Expired("t:s:404") || c.Expired("t:s:1") || c.Expired("heavy") {
		t.Fatal("Expired is wrong")
	}
}

func TestResolveRefusesAPoorTypedMatch(t *testing.T) {
	_, _, refusal := core().Resolve(context.Background(), "god bless the broken road")
	if !strings.HasPrefix(refusal, `Nothing close to "god bless the broken road"`) {
		t.Fatalf("refusal = %q", refusal)
	}
}

func TestCompleteLabelsTellVersionsApart(t *testing.T) {
	c := New(func() library.Library { return versions{} })
	var names []string
	for _, ch := range c.Complete(context.Background(), "beach", nil) {
		names = append(names, ch.(discord.AutocompleteChoiceString).Name)
	}
	want := []string{
		"♪ Take Me to the Beach · Imagine Dragons — LOOM",
		"♪ Take Me to the Beach · Imagine Dragons feat. Ado — Take Me to the Beach",
	}
	if strings.Join(names, " | ") != strings.Join(want, " | ") {
		t.Fatalf("names = %q", names)
	}
}

type versions struct{ library.Library }

func (versions) Search(context.Context, string) (library.SearchResult, error) {
	return library.SearchResult{Tracks: []library.Track{
		{ID: "s:1", Title: "Take Me to the Beach", Artist: "Imagine Dragons", Album: "LOOM"},
		{ID: "s:2", Title: "Take Me to the Beach", Artist: "Imagine Dragons feat. Ado", Album: "Take Me to the Beach"},
	}}, nil
}
func (versions) Playlists(context.Context) ([]library.Playlist, error) { return nil, nil }

type five struct{ library.Library }

func (five) Search(context.Context, string) (library.SearchResult, error) {
	var ts []library.Track
	for _, id := range []string{"1", "2", "3", "4", "5"} {
		ts = append(ts, library.Track{ID: "s:" + id, Title: "Song " + id, Artist: "Band"})
	}
	return library.SearchResult{Tracks: ts, Albums: []library.Album{{ID: "s:9", Title: "Album", Artist: "Band"}}}, nil
}
func (five) Playlists(context.Context) ([]library.Playlist, error) { return nil, nil }

func TestCompletePutsAskedTracksFirst(t *testing.T) {
	c := New(func() library.Library { return five{} })
	asks := map[string]history.Ask{
		"s:2": {Others: 3},          // others asked a lot
		"s:4": {Mine: 1},            // mine once: still ahead of everyone else's
		"s:5": {Mine: 2, Others: 1}, // mine twice
		"s:3": {Others: 5},          // others asked the most
	}
	var names []string
	for _, ch := range c.Complete(context.Background(), "song", asks) {
		names = append(names, ch.(discord.AutocompleteChoiceString).Name)
	}
	want := []string{
		"★ Song 5 · Band", "★ Song 4 · Band", // mine, most asked first
		"★ Song 3 · Band", "★ Song 2 · Band", // everyone else's
		"♪ Song 1 · Band", // never asked: the library's order
		"◎ Album · Band",
	}
	if strings.Join(names, " | ") != strings.Join(want, " | ") {
		t.Fatalf("names = %q", names)
	}
	if ts, label, refusal := c.Resolve(context.Background(), "t:s:5"); len(ts) != 1 || label != "Song 5 · Band" || refusal != "" {
		t.Fatalf("resolve = %d %q %q", len(ts), label, refusal)
	}
}

func TestCompleteWithoutAsksKeepsTheLibraryOrder(t *testing.T) {
	c := New(func() library.Library { return five{} })
	chs := c.Complete(context.Background(), "song", nil)
	if n := chs[0].(discord.AutocompleteChoiceString).Name; n != "♪ Song 1 · Band" {
		t.Fatalf("first = %q", n)
	}
}

type artistOnly struct{ library.Library }

// A search by artist name: the library answers with albums and no tracks.
func (artistOnly) Search(_ context.Context, q string) (library.SearchResult, error) {
	res := library.SearchResult{Albums: []library.Album{{ID: "s:9", Title: "F8", Artist: "Five Finger Death Punch"}}}
	if strings.HasPrefix(strings.ToLower(q), "gone") {
		res.Tracks = []library.Track{{ID: "s:20", Title: "Gone", Artist: "Atreyu"}, {ID: "s:1", Title: "Gone Away", Artist: "Five Finger Death Punch"}}
	}
	return res, nil
}
func (artistOnly) Playlists(context.Context) ([]library.Playlist, error) { return nil, nil }

func asked(id, title, artist string, mine, others float64) history.Ask {
	return history.Ask{Mine: mine, Others: others, Track: library.Track{ID: id, Title: title, Artist: artist}}
}

func completeNames(c *Core, q string, asks map[string]history.Ask) []string {
	var names []string
	for _, ch := range c.Complete(context.Background(), q, asks) {
		names = append(names, ch.(discord.AutocompleteChoiceString).Name)
	}
	return names
}

func TestCompleteAddsAskedTracksTheLibraryLeftOut(t *testing.T) {
	c := New(func() library.Library { return artistOnly{} })
	asks := map[string]history.Ask{
		"s:1": asked("s:1", "Gone Away", "Five Finger Death Punch", 0, 5),
		"s:2": asked("s:2", "Bad Company", "Five Finger Death Punch", 1, 0),
		"s:3": asked("s:3", "Jenny", "Nothing More", 8, 0), // other artist: not offered
	}
	want := []string{"★ Bad Company · Five Finger Death Punch", "★ Gone Away · Five Finger Death Punch", "◎ F8 · Five Finger Death Punch"}
	// the last word is still being typed
	if got := completeNames(c, "Five finger dea", asks); strings.Join(got, " | ") != strings.Join(want, " | ") {
		t.Fatalf("names = %q", got)
	}
	if ts, label, refusal := c.Resolve(context.Background(), "t:s:2"); len(ts) != 1 || ts[0].Title != "Bad Company" || label != "Bad Company · Five Finger Death Punch" || refusal != "" {
		t.Fatalf("resolve = %+v %q %q", ts, label, refusal)
	}
	// a track the library did return is not listed twice
	want = []string{"★ Gone Away · Five Finger Death Punch", "♪ Gone · Atreyu", "◎ F8 · Five Finger Death Punch"}
	if got := completeNames(c, "gone", asks); strings.Join(got, " | ") != strings.Join(want, " | ") {
		t.Fatalf("names = %q", got)
	}
	// words inside a word, or too little typed, add nothing
	for _, q := range []string{"inger", "fi", ""} {
		if got := completeNames(c, q, asks); len(got) != 1 {
			t.Fatalf("%q → %q", q, got)
		}
	}
}

func TestCompleteAddsAtMostTenAskedTracks(t *testing.T) {
	c := New(func() library.Library { return artistOnly{} })
	asks := map[string]history.Ask{}
	for i := 1; i <= 14; i++ {
		id := fmt.Sprintf("s:%d", 100+i)
		asks[id] = asked(id, fmt.Sprintf("Song %02d", i), "Five Finger Death Punch", float64(i), 0)
	}
	got := completeNames(c, "five finger", asks)
	if len(got) != 11 || got[0] != "★ Song 14 · Five Finger Death Punch" || got[9] != "★ Song 05 · Five Finger Death Punch" || got[10] != "◎ F8 · Five Finger Death Punch" {
		t.Fatalf("names = %q", got)
	}
}
