package library

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-server/internal/catalog"
)

// writeFiles is writeFile for each slash path, as a small file.
func writeFiles(t *testing.T, root string, files ...string) {
	t.Helper()
	for _, f := range files {
		writeFile(t, root, f, []byte("x"))
	}
}

func podcasts(root string) catalog.Library {
	return catalog.Library{Root: root, Kind: catalog.KindPodcasts}
}

// server#179: a podcast library's root may hold its shows, never audiobooks.
func TestCheckPodcastRoot(t *testing.T) {
	t.Parallel()
	cat, _ := newHealthCatalog(t)
	s := NewScanner(cat, "a-probe-that-must-never-run", slog.Default())
	for _, tc := range []struct {
		name  string
		files []string
		books bool
	}{
		{"empty", nil, false},
		{"no audio", []string{"notes.txt", "Photos/2024/cover.jpg"}, false},
		{"moved-in shows", []string{".audiosilo/library.json", "Show/feed.json", "Show/2026-01-01 One.mp3", "Show/cover.jpg", "Other/feed.json", "Other/Two.m4a"}, false},
		{"a show with folders of its own", []string{"Show/feed.json", "Show/extras/clip.mp3"}, false},
		{"hidden files and folders", []string{"._One.mp3", ".audiosilo/trash/One.mp3", ".Trash-1000/files/Book.m4b", "Show/.part.mp3"}, false},
		{"a NAS's own folders", []string{"#recycle/Old Book/Book.m4b", "@eaDir/Book.m4b", "lost+found/a.mp3", "@Recycle/Old Book/Book.m4b", "@Recently-Snapshot/daily/Book.m4b"}, false},
		{"an audiobook at the root", []string{"Book.m4b"}, true},
		{"a book folder", []string{"Book/01.mp3"}, true},
		{"author and title folders", []string{"Author/Title/Book.M4B"}, true},
		{"author, series, title and disc folders", []string{"Author/Series/Title/CD 1/01.mp3"}, true},
		{"a book beside a show", []string{"Show/feed.json", "Show/One.mp3", "Author/Title/Book.m4b"}, true},
		{"a loose file beside a show", []string{"Show/feed.json", "Show/One.mp3", "One.mp3"}, true},
		{"a feed.json below a top-level folder", []string{"Podcasts/Show/feed.json", "Podcasts/Show/One.mp3"}, true},
		{"a show folder itself", []string{"feed.json", "One.mp3"}, true},
		{"audio past the depth looked at", []string{"1/2/3/4/5/Book.m4b"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			writeFiles(t, root, tc.files...)
			err := s.CheckPodcastRoot(t.Context(), podcasts(root))
			if errors.Is(err, ErrFolderHasBooks) != tc.books || (err != nil) != tc.books {
				t.Errorf("CheckPodcastRoot = %v, want refused %t", err, tc.books)
			}
		})
	}
}

// A show folder whose listing an error cut off before its feed.json is no
// audiobook folder, while audio listed at the root or deeper before one still
// counts. Not parallel: it swaps podcastReadDir.
func TestCheckPodcastRootListingCutOff(t *testing.T) {
	cat, _ := newHealthCatalog(t)
	s := NewScanner(cat, "a-probe-that-must-never-run", slog.Default())
	was := podcastReadDir
	t.Cleanup(func() { podcastReadDir = was })
	for _, tc := range []struct {
		cut   string // the folder whose listing fails once its audio is listed
		files []string
		books bool
	}{
		{"Show", []string{"Show/One.mp3", "Show/feed.json"}, false},
		{"", []string{"Book.m4b", "Show/feed.json"}, true},
		{"Author/Title", []string{"Author/Title/Book.m4b", "Author/Title/cover.jpg"}, true},
	} {
		root := t.TempDir()
		writeFiles(t, root, tc.files...)
		cut := filepath.Join(root, filepath.FromSlash(tc.cut))
		podcastReadDir = func(ctx context.Context, p string, timeout time.Duration) ([]fs.DirEntry, error) {
			entries, err := was(ctx, p, timeout)
			if err == nil && p == cut {
				entries = slices.DeleteFunc(entries, func(e fs.DirEntry) bool { return !isAudioEntry(e, "", nil) })
				err = &fs.PathError{Op: "readdirent", Path: p, Err: syscall.EIO}
			}
			return entries, err
		}
		if err := s.CheckPodcastRoot(t.Context(), podcasts(root)); errors.Is(err, ErrFolderHasBooks) != tc.books || (err != nil) != tc.books {
			t.Errorf("listing of %q cut off: %v, want refused %t", tc.cut, err, tc.books)
		}
	}
}

// What can't be read is never taken for books, and the walk is bounded.
func TestCheckPodcastRootUnreadAndBounds(t *testing.T) {
	t.Parallel()
	cat, _ := newHealthCatalog(t)
	s := NewScanner(cat, "a-probe-that-must-never-run", slog.Default())
	root := t.TempDir()
	if err := s.CheckPodcastRoot(t.Context(), podcasts(filepath.Join(root, "missing"))); err != nil {
		t.Errorf("a missing folder: %v", err)
	}
	writeFiles(t, root, "a.txt", "b.txt", "Author/Book.m4b")
	seen := func(root string, limit int) bool {
		return audioOutsideShows(s.podcastLooks(t.Context()), root, 0, &limit)
	}
	// Three entries at the root, then the book's: the fourth is past a limit of 3.
	if seen(root, 3) || !seen(root, 4) {
		t.Error("the walk does not stop at its limit of entries")
	}
	// Three authors, then the first one's title and its book: the other two
	// authors are never listed.
	many := t.TempDir()
	writeFiles(t, many, "A/Title/Book.m4b", "B/Title/Book.m4b", "C/Title/Book.m4b")
	if seen(many, 4) || !seen(many, 5) {
		t.Error("the walk lists every author before the first one's book")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := s.CheckPodcastRoot(ctx, podcasts(root)); !errors.Is(err, context.Canceled) {
		t.Errorf("a request that ended: %v, want context.Canceled", err)
	}
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("folders can't be made unreadable here")
	}
	author := filepath.Join(root, "Author")
	if err := os.Chmod(author, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(author, 0o700) })
	if err := s.CheckPodcastRoot(t.Context(), podcasts(root)); err != nil {
		t.Errorf("an unreadable folder below the root: %v", err)
	}
	if err := s.CheckPodcastRoot(t.Context(), podcasts(author)); err != nil {
		t.Errorf("an unreadable root: %v", err)
	}
}
