package catalog

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/kodestar/audiosilo-server/internal/metadata"
)

// Phase 3: scan history, Health issues and their ignores.

func TestScanRunsRecordAndRetain(t *testing.T) {
	t.Parallel()
	c, ctx := newTestCatalog(t)
	lib, _ := c.CreateLibrary(ctx, Library{Name: "L", Root: "/tmp/l"})
	other, _ := c.CreateLibrary(ctx, Library{Name: "O", Root: "/tmp/o"})
	uid := seedUser(t, c, ctx)

	id, err := c.StartScanRun(ctx, lib.ID, "manual", &uid)
	if err != nil {
		t.Fatal(err)
	}
	log := []RunEvent{{Kind: "started"}, {Kind: "removed", Path: "Gone/Book"}, {Kind: "finished"}}
	if err := c.FinishScanRun(ctx, id, RunOK, ScanCounts{Books: 3, Added: 1, Removed: 1}, log); err != nil {
		t.Fatal(err)
	}
	run, err := c.GetScanRun(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != RunOK || run.Added != 1 || run.Removed != 1 || run.StartedByName != "u" ||
		run.LibraryName != "L" || run.FinishedAt == nil || len(run.Log) != 3 || run.Log[1].Path != "Gone/Book" {
		t.Fatalf("run = %+v", run)
	}
	if _, err := c.GetScanRun(ctx, id+100); err != ErrNotFound {
		t.Fatalf("missing run = %v, want ErrNotFound", err)
	}

	// A run left open by a server that stopped is marked interrupted.
	open, _ := c.StartScanRun(ctx, other.ID, "startup", nil)
	if err := c.InterruptScanRuns(ctx); err != nil {
		t.Fatal(err)
	}
	if r, _ := c.GetScanRun(ctx, open); r.Status != RunInterrupted || r.FinishedAt == nil {
		t.Fatalf("open run after restart = %+v", r)
	}
	if at, _ := c.LastScanFinished(ctx); at != *run.FinishedAt {
		t.Fatalf("last finished = %q, want %q (an interrupted run isn't a check)", at, *run.FinishedAt)
	}

	// Only the newest maxScanRunsPerLibrary are kept, per library.
	for range maxScanRunsPerLibrary + 5 {
		id, _ := c.StartScanRun(ctx, lib.ID, "schedule", nil)
		if err := c.FinishScanRun(ctx, id, RunOK, ScanCounts{}, nil); err != nil {
			t.Fatal(err)
		}
	}
	all, _ := c.ListScanRuns(ctx, lib.ID, 0, 200)
	if len(all) != maxScanRunsPerLibrary {
		t.Fatalf("kept %d runs, want %d", len(all), maxScanRunsPerLibrary)
	}
	if o, _ := c.ListScanRuns(ctx, other.ID, 0, 200); len(o) != 1 {
		t.Fatalf("the other library's history was trimmed: %d", len(o))
	}
	// Paging: older than a run id.
	page, _ := c.ListScanRuns(ctx, lib.ID, all[9].ID, 5)
	if len(page) != 5 || page[0].ID >= all[9].ID {
		t.Fatalf("page before %d = %+v", all[9].ID, page)
	}
	starts, _ := c.LastScanStarts(ctx)
	if starts[lib.ID].IsZero() || starts[other.ID].IsZero() {
		t.Fatalf("last starts = %v", starts)
	}
}

// issueBooks seeds one book per issue kind (plus a healthy one).
func issueBooks(t *testing.T, c *Catalog, libID int64) {
	t.Helper()
	yes, no := true, false
	two := 2
	chapters := []metadata.Chapter{{Index: 0, Title: "1"}, {Index: 1, Title: "2"}}
	for _, b := range []*Book{
		{RelPath: "healthy", Title: "Healthy", Author: "A", ASIN: "B1", Duration: 9000, Codec: "aac", HasCover: &yes, Chapters: chapters},
		{RelPath: "nocover", Title: "No Cover", Author: "A", ASIN: "B2", Codec: "aac", HasCover: &no, Chapters: chapters},
		{RelPath: "unchecked", Title: "Unchecked", Author: "A", ASIN: "B3", Codec: "aac", Chapters: chapters}, // has_cover NULL
		{RelPath: "long", Title: "Long", Author: "A", ASIN: "B4", Duration: 3 * 3600, Codec: "aac", HasCover: &yes},
		{RelPath: "ac3", Title: "AC3", Author: "A", ASIN: "B5", Codec: "ac3", HasCover: &yes, Chapters: chapters},
		{RelPath: "suspect", Title: "Suspect", Author: "A", ASIN: "B6", IsFolder: true, Codec: "aac", HasCover: &yes, Chapters: chapters, SuspectParts: &two},
		{RelPath: "broken", Title: "Broken", Author: "A", ASIN: "B7", Codec: "aac", HasCover: &yes, Chapters: chapters,
			ScanError: "empty_file", ScanErrorFile: "broken/02.mp3"},
		{RelPath: "unmatched", Title: "Unmatched", Author: "A", Codec: "aac", HasCover: &yes, Chapters: chapters},
	} {
		b.LibraryID = libID
		if _, err := c.UpsertBook(t.Context(), b); err != nil {
			t.Fatal(err)
		}
	}
}

func TestIssueCountsAndIgnores(t *testing.T) {
	t.Parallel()
	c, ctx := newTestCatalog(t)
	lib, _ := c.CreateLibrary(ctx, Library{Name: "L", Root: "/tmp/l"})
	issueBooks(t, c, lib.ID)
	uid := seedUser(t, c, ctx)

	want := map[string]string{
		IssueNoCover: "nocover", IssueNoChapters: "long", IssueTranscode: "ac3",
		IssueSuspect: "suspect", IssueScanError: "broken", IssueUnmatched: "unmatched",
	}
	kinds := []string{IssueNoCover, IssueNoChapters, IssueTranscode, IssueSuspect, IssueScanError, IssueUnmatched}
	counts, err := c.IssueCounts(ctx, kinds)
	if err != nil {
		t.Fatal(err)
	}
	for _, ic := range counts {
		if ic.Count != 1 || len(ic.Samples) != 1 || ic.Samples[0].Path != want[ic.Kind] {
			t.Errorf("%s = %+v, want just %q", ic.Kind, ic, want[ic.Kind])
		}
		// The list for the kind is the same set the count saw.
		page, err := c.ListAdminBooks(ctx, AdminListOptions{Filter: BookFilter{Issue: ic.Kind}})
		if err != nil || len(page.Books) != 1 || page.Books[0].Path != want[ic.Kind] {
			t.Errorf("%s list = %+v (err %v)", ic.Kind, page, err)
		}
	}

	ref := []Ref{{LibraryID: lib.ID, Path: "nocover"}}
	if err := c.IgnoreIssue(ctx, IssueNoCover, ref, uid); err != nil {
		t.Fatal(err)
	}
	if err := c.IgnoreIssue(ctx, IssueNoCover, ref, uid); err != nil { // idempotent
		t.Fatal(err)
	}
	counts, _ = c.IssueCounts(ctx, []string{IssueNoCover})
	if counts[0].Count != 0 || counts[0].Ignored != 1 {
		t.Fatalf("after ignoring: %+v", counts[0])
	}
	ignored, _ := c.ListAdminBooks(ctx, AdminListOptions{Filter: BookFilter{Issue: IssueNoCover, IssueIgnored: true}})
	if len(ignored.Books) != 1 || ignored.Books[0].Path != "nocover" {
		t.Fatalf("ignored list = %+v", ignored.Books)
	}
	// An ignore follows the book when it moves.
	if err := c.MoveDurableState(ctx, lib.ID, "nocover", "moved/nocover"); err != nil {
		t.Fatal(err)
	}
	var path string
	if err := c.db.QueryRowContext(ctx, `SELECT path FROM issue_ignores`).Scan(&path); err != nil || path != "moved/nocover" {
		t.Fatalf("ignore after the move is at %q (err %v)", path, err)
	}
	if err := c.UnignoreIssue(ctx, IssueNoCover, []Ref{{LibraryID: lib.ID, Path: "moved/nocover"}}); err != nil {
		t.Fatal(err)
	}

	if err := c.IgnoreIssue(ctx, "bogus", ref, uid); err == nil {
		t.Fatal("an unknown kind was accepted")
	}
	// An ignore for a library that doesn't exist is dropped, not an error.
	if err := c.IgnoreIssue(ctx, IssueNoCover, []Ref{{LibraryID: 999, Path: "x"}}, uid); err != nil {
		t.Fatal(err)
	}
}

// DuplicateGroups is the tests' first page of groups (DuplicatePage without a
// limit or cursor).
func (c *Catalog) DuplicateGroups(ctx context.Context, libraryID int64, ignored, across bool) ([]DuplicateGroup, error) {
	page, err := c.DuplicatePage(ctx, DuplicateQuery{LibraryID: libraryID, Ignored: ignored, Across: across})
	return page.Groups, err
}

func TestDuplicateGroups(t *testing.T) {
	t.Parallel()
	c, ctx := newTestCatalog(t)
	lib, _ := c.CreateLibrary(ctx, Library{Name: "L", Root: "/tmp/l"})
	other, _ := c.CreateLibrary(ctx, Library{Name: "O", Root: "/tmp/o"})
	uid := seedUser(t, c, ctx)
	for _, b := range []*Book{
		// Same audio (fingerprint and size): one copy is an m4b, kept.
		{LibraryID: lib.ID, RelPath: "Dune", Title: "Dune", Author: "Frank Herbert", Format: "m4b", ContentHash: "h1", Size: 100, Duration: 3600},
		{LibraryID: lib.ID, RelPath: "Dune (copy)", Title: "Dune rip", Author: "X", Format: "m4b", ContentHash: "h1", Size: 100, Duration: 3600},
		// Same fingerprint, different size: an identical first part, not a copy.
		{LibraryID: lib.ID, RelPath: "Intro A", Title: "A", Author: "Y", ContentHash: "h2", Size: 10},
		{LibraryID: lib.ID, RelPath: "Intro B", Title: "B", Author: "Z", ContentHash: "h2", Size: 20},
		// Same author/title/narrator and length: an mp3 rip and an m4b.
		{LibraryID: lib.ID, RelPath: "Hail Mary mp3", IsFolder: true, Title: "Project Hail Mary", Author: "Andy Weir", Format: "mp3", Duration: 58000, Size: 500},
		{LibraryID: lib.ID, RelPath: "Hail Mary", Title: "Project Hail Mary", Author: "Andy Weir", Format: "m4b", Duration: 58020, Size: 400},
		// Same title, very different length: an abridged edition, not a copy.
		{LibraryID: lib.ID, RelPath: "Hail Mary abridged", Title: "Project Hail Mary", Author: "Andy Weir", Format: "m4b", Duration: 20000},
		// The same book in another library is deliberate.
		{LibraryID: other.ID, RelPath: "Dune", Title: "Dune", Author: "Frank Herbert", Format: "m4b", ContentHash: "h1", Size: 100},
	} {
		if _, err := c.UpsertBook(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	groups, err := c.DuplicateGroups(ctx, 0, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 2 {
		t.Fatalf("groups = %+v, want 2", groups)
	}
	byKeep := map[string]DuplicateGroup{}
	for _, g := range groups {
		if len(g.Books) != 2 {
			t.Fatalf("group %+v, want 2 copies", g)
		}
		byKeep[g.Books[0].Path] = g
	}
	if g := byKeep["Dune"]; g.Reason != dupSameFiles || g.Books[1].Path != "Dune (copy)" {
		t.Fatalf("Dune group = %+v", g)
	}
	if g := byKeep["Hail Mary"]; g.Reason != dupSameBook || g.Books[1].Path != "Hail Mary mp3" {
		t.Fatalf("Hail Mary group = %+v (the m4b is the copy to keep)", g)
	}

	// "They're different books": every member ignored hides the group...
	ignore := []Ref{{LibraryID: lib.ID, Path: "Hail Mary"}, {LibraryID: lib.ID, Path: "Hail Mary mp3"}}
	if err := c.IgnoreIssue(ctx, IssueDuplicate, ignore, uid); err != nil {
		t.Fatal(err)
	}
	if groups, _ := c.DuplicateGroups(ctx, lib.ID, false, false); len(groups) != 1 {
		t.Fatalf("after ignoring a group: %+v", groups)
	}
	counts, _ := c.IssueCounts(ctx, []string{IssueDuplicate})
	if counts[0].Count != 1 || counts[0].Ignored != 1 {
		t.Fatalf("duplicate counts = %+v", counts[0])
	}
	// ... until a new copy turns up.
	if _, err := c.UpsertBook(ctx, &Book{LibraryID: lib.ID, RelPath: "Hail Mary 2", Title: "Project Hail Mary",
		Author: "Andy Weir", Format: "m4b", Duration: 58010}); err != nil {
		t.Fatal(err)
	}
	if groups, _ := c.DuplicateGroups(ctx, lib.ID, false, false); len(groups) != 2 {
		t.Fatalf("a new copy didn't bring the group back: %+v", groups)
	}
}

// TestDuplicatePage: the groups a page at a time, in the unpaged order, each
// cursor the last group's place; a group that leaves between pages moves
// nothing else; the last page has no cursor; total counts every page's groups.
func TestDuplicatePage(t *testing.T) {
	t.Parallel()
	c, ctx := newTestCatalog(t)
	lib, _ := c.CreateLibrary(ctx, Library{Name: "L", Root: "/tmp/l"})
	uid := seedUser(t, c, ctx)
	// Seven pairs of identical audio, "Book 1" .. "Book 7" kept over their copies.
	// Lower case paths sort among upper case ones (compareFold), as the list does.
	names := []string{"Book 1", "book 2", "Book 3", "book 4", "Book 5", "book 6", "Book 7"}
	for i, name := range names {
		hash := fmt.Sprintf("h%d", i)
		for _, b := range []*Book{
			{LibraryID: lib.ID, RelPath: name, Title: name, Format: "m4b", ContentHash: hash, Size: 100},
			{LibraryID: lib.ID, RelPath: "zz/" + name, Title: name, Format: "mp3", ContentHash: hash, Size: 100},
		} {
			if _, err := c.UpsertBook(ctx, b); err != nil {
				t.Fatal(err)
			}
		}
	}
	all, err := c.DuplicateGroups(ctx, lib.ID, false, false)
	if err != nil || len(all) != len(names) {
		t.Fatalf("unpaged = %d groups (%v), want %d", len(all), err, len(names))
	}
	keeps := func(gs []DuplicateGroup) []string {
		var out []string
		for _, g := range gs {
			out = append(out, g.Books[0].Path)
		}
		return out
	}
	if got := keeps(all); !slices.Equal(got, names) {
		t.Fatalf("unpaged order = %v, want %v", got, names)
	}

	var paged []string
	cursor, pages := "", 0
	for {
		page, err := c.DuplicatePage(ctx, DuplicateQuery{LibraryID: lib.ID, Limit: 3, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		pages++
		if page.Total != len(names) {
			t.Fatalf("page %d total = %d, want %d", pages, page.Total, len(names))
		}
		if len(page.Groups) > 3 || len(page.Groups) == 0 {
			t.Fatalf("page %d = %d groups", pages, len(page.Groups))
		}
		paged = append(paged, keeps(page.Groups)...)
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	if pages != 3 || !slices.Equal(paged, names) {
		t.Fatalf("paged %d pages: %v, want 3 pages of %v", pages, paged, names)
	}

	// The cursor names a place, not a group: the first page's last group leaving
	// (ignored) still has the second page start after it.
	first, err := c.DuplicatePage(ctx, DuplicateQuery{LibraryID: lib.ID, Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	gone := first.Groups[2].Books
	refs := []Ref{{LibraryID: lib.ID, Path: gone[0].Path}, {LibraryID: lib.ID, Path: gone[1].Path}}
	if err := c.IgnoreIssue(ctx, IssueDuplicate, refs, uid); err != nil {
		t.Fatal(err)
	}
	second, err := c.DuplicatePage(ctx, DuplicateQuery{LibraryID: lib.ID, Limit: 3, Cursor: first.NextCursor})
	if err != nil {
		t.Fatal(err)
	}
	if got := keeps(second.Groups); !slices.Equal(got, names[3:6]) || second.Total != len(names)-1 {
		t.Fatalf("after an ignore: page 2 = %v (total %d), want %v", got, second.Total, names[3:6])
	}
	// The ignored view pages the same way: one group, no cursor.
	ign, err := c.DuplicatePage(ctx, DuplicateQuery{LibraryID: lib.ID, Ignored: true, Limit: 3})
	if err != nil || len(ign.Groups) != 1 || ign.NextCursor != "" || ign.Total != 1 {
		t.Fatalf("ignored page = %+v %v", ign, err)
	}
	// Past the end: an empty page, never null.
	last := encodeCursor("zzz", lib.ID)
	if end, err := c.DuplicatePage(ctx, DuplicateQuery{LibraryID: lib.ID, Cursor: last}); err != nil ||
		end.Groups == nil || len(end.Groups) != 0 || end.NextCursor != "" {
		t.Fatalf("past the end = %+v %v", end, err)
	}
	if _, err := c.DuplicatePage(ctx, DuplicateQuery{Cursor: "not a cursor!"}); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("bad cursor err = %v, want ErrInvalidCursor", err)
	}
}

// TestDuplicatePageBookBound: a page ends before the group that would take it
// past maxDuplicatePageBooks copies, but always holds one group.
func TestDuplicatePageBookBound(t *testing.T) {
	t.Parallel()
	c, ctx := newTestCatalog(t)
	lib, _ := c.CreateLibrary(ctx, Library{Name: "L", Root: "/tmp/l"})
	big := maxDuplicatePageBooks/2 + 10
	for g, name := range []string{"A", "B"} {
		for i := range big {
			if _, err := c.UpsertBook(ctx, &Book{LibraryID: lib.ID, RelPath: fmt.Sprintf("%s/%03d", name, i),
				Title: name, ContentHash: fmt.Sprintf("h%d", g), Size: 100}); err != nil {
				t.Fatal(err)
			}
		}
	}
	page, err := c.DuplicatePage(ctx, DuplicateQuery{LibraryID: lib.ID, Limit: 50})
	if err != nil || len(page.Groups) != 1 || len(page.Groups[0].Books) != big || page.NextCursor == "" || page.Total != 2 {
		t.Fatalf("first page = %d groups, cursor %q, total %d (%v), want one of %d and a cursor",
			len(page.Groups), page.NextCursor, page.Total, err, big)
	}
	next, err := c.DuplicatePage(ctx, DuplicateQuery{LibraryID: lib.ID, Limit: 50, Cursor: page.NextCursor})
	if err != nil || len(next.Groups) != 1 || next.Groups[0].Books[0].Path[:1] != "B" || next.NextCursor != "" {
		t.Fatalf("second page = %+v %v", next.Groups, err)
	}
	// A caller that doesn't page gets every group (up to 500) at once, as before.
	if all, err := c.DuplicateGroups(ctx, lib.ID, false, false); err != nil || len(all) != 2 {
		t.Fatalf("unpaged = %d groups (%v), want 2", len(all), err)
	}
}

// TestDuplicateKeepsMoreChapters (server#673): between copies equal in format
// and files whose bitrates round to the same kbps the one with more chapters is
// worth keeping, even over the copy people listen to; quality still beats
// chapters, and equal chapters fall to listeners.
func TestDuplicateKeepsMoreChapters(t *testing.T) {
	t.Parallel()
	c, ctx := newTestCatalog(t)
	lib, _ := c.CreateLibrary(ctx, Library{Name: "L", Root: "/tmp/l"})
	uid := seedUser(t, c, ctx)
	chapters := func(n int) []metadata.Chapter {
		out := make([]metadata.Chapter, n)
		for i := range out {
			out[i] = metadata.Chapter{Index: i, Title: fmt.Sprint(i + 1)}
		}
		return out
	}
	for _, b := range []*Book{
		// Same audio and quality: 14 chapters (listened to) against 79.
		{LibraryID: lib.ID, RelPath: "A few", Title: "Dune", Author: "Frank Herbert", Format: "m4b", ContentHash: "h1", Size: 100, Duration: 3600, Chapters: chapters(14)},
		{LibraryID: lib.ID, RelPath: "B many", Title: "Dune", Author: "Frank Herbert", Format: "m4b", ContentHash: "h1", Size: 100, Duration: 3600, Chapters: chapters(79)},
		// An m4b with fewer chapters still beats an mp3 with more.
		{LibraryID: lib.ID, RelPath: "C m4b", Title: "Emma", Author: "Jane Austen", Format: "m4b", ContentHash: "h2", Size: 50, Duration: 600, Chapters: chapters(2)},
		{LibraryID: lib.ID, RelPath: "D mp3", Title: "Emma", Author: "Jane Austen", Format: "mp3", ContentHash: "h2", Size: 50, Duration: 600, Chapters: chapters(30)},
		// Copies a few bytes of chapter marks apart (the same kbps): the one with
		// more chapters, though the other's exact bitrate is higher.
		{LibraryID: lib.ID, RelPath: "G few", Title: "Halo", Author: "Karen Traviss", Format: "m4b", Size: 886_004_000, Duration: 55860, Chapters: chapters(14)},
		{LibraryID: lib.ID, RelPath: "H many", Title: "Halo", Author: "Karen Traviss", Format: "m4b", Size: 886_000_000, Duration: 55860, Chapters: chapters(79)},
		// A bitrate twice the other's still beats more chapters.
		{LibraryID: lib.ID, RelPath: "I 128k", Title: "Persuasion", Author: "Jane Austen", Format: "m4b", Size: 57_600_000, Duration: 3600, Chapters: chapters(2)},
		{LibraryID: lib.ID, RelPath: "J 64k", Title: "Persuasion", Author: "Jane Austen", Format: "m4b", Size: 28_800_000, Duration: 3600, Chapters: chapters(30)},
		// Equal chapters: the one listened to.
		{LibraryID: lib.ID, RelPath: "E quiet", Title: "Ulysses", Author: "James Joyce", Format: "m4b", ContentHash: "h3", Size: 70, Duration: 900, Chapters: chapters(5)},
		{LibraryID: lib.ID, RelPath: "F heard", Title: "Ulysses", Author: "James Joyce", Format: "m4b", ContentHash: "h3", Size: 70, Duration: 900, Chapters: chapters(5)},
	} {
		if _, err := c.UpsertBook(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{"A few", "F heard"} {
		if _, err := c.SaveProgress(ctx, uid, Progress{Ref: Ref{LibraryID: lib.ID, Path: path}, Position: 5, Duration: 900}); err != nil {
			t.Fatal(err)
		}
	}
	groups, err := c.DuplicateGroups(ctx, lib.ID, false, false)
	if err != nil {
		t.Fatal(err)
	}
	kept := map[string]string{} // title -> the kept copy
	for _, g := range groups {
		kept[g.Books[0].Title] = g.Books[0].Path
	}
	want := map[string]string{"Dune": "B many", "Emma": "C m4b", "Halo": "H many", "Persuasion": "I 128k", "Ulysses": "F heard"}
	if !maps.Equal(kept, want) {
		t.Fatalf("kept copies = %v, want %v", kept, want)
	}
}

// TestDuplicateGroupsAcross: asked for (#165), copies in different libraries
// group, each naming its library; a library's view keeps only the groups holding
// one of its books; the Health count stays per library.
func TestDuplicateGroupsAcross(t *testing.T) {
	t.Parallel()
	c, ctx := newTestCatalog(t)
	lib, _ := c.CreateLibrary(ctx, Library{Name: "Fiction", Root: "/tmp/f"})
	other, _ := c.CreateLibrary(ctx, Library{Name: "Kids", Root: "/tmp/k"})
	third, _ := c.CreateLibrary(ctx, Library{Name: "Archive", Root: "/tmp/a"})
	for _, b := range []*Book{
		{LibraryID: lib.ID, RelPath: "Dune", Title: "Dune", Author: "Frank Herbert", Format: "m4b", ContentHash: "h1", Size: 100, Duration: 3600},
		{LibraryID: other.ID, RelPath: "Dune", Title: "Dune", Author: "Frank Herbert", Format: "mp3", ContentHash: "h1", Size: 100, Duration: 3600},
		// A pair only in the other two libraries.
		{LibraryID: other.ID, RelPath: "Mort", Title: "Mort", Author: "Terry Pratchett", ASIN: "B000000001", Duration: 30000},
		{LibraryID: third.ID, RelPath: "Mort", Title: "Mort", Author: "Terry Pratchett", ASIN: "B000000001", Duration: 30000},
	} {
		if _, err := c.UpsertBook(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	if groups, _ := c.DuplicateGroups(ctx, 0, false, false); len(groups) != 0 {
		t.Fatalf("without across = %+v, want none", groups)
	}
	all, err := c.DuplicateGroups(ctx, 0, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Fatalf("across = %+v, want 2 groups", all)
	}
	dune := all[0]
	if dune.Books[0].Path != "Dune" || dune.Reason != dupSameFiles {
		t.Fatalf("dune = %+v", dune)
	}
	libs := map[string]bool{}
	for _, b := range dune.Books {
		libs[b.LibraryName] = b.LibraryID != 0
	}
	if !libs["Fiction"] || !libs["Kids"] {
		t.Fatalf("dune copies name libraries %v, want Fiction and Kids", libs)
	}
	// Fiction's view: only the group one of its books is in.
	if groups, _ := c.DuplicateGroups(ctx, lib.ID, false, true); len(groups) != 1 || groups[0].Books[0].Path != "Dune" {
		t.Fatalf("Fiction across = %+v, want Dune only", groups)
	}
	if groups, _ := c.DuplicateGroups(ctx, third.ID, false, true); len(groups) != 1 || groups[0].Reason != dupSameID {
		t.Fatalf("Archive across = %+v, want Mort only", groups)
	}
	// The Health count never groups across libraries.
	counts, _ := c.IssueCounts(ctx, []string{IssueDuplicate})
	if counts[0].Count != 0 {
		t.Fatalf("duplicate count = %+v, want 0", counts[0])
	}
}

// Each group's reason names the strongest claim its joins support, a shared
// ASIN/ISBN of different lengths outranking all (issue #129).
func TestDuplicateReasons(t *testing.T) {
	t.Parallel()
	const (
		h57 = 5*3600 + 57*60 // The Burning [Dramatized Adaptation]
		h13 = 7*3600 + 13*60 // The Burning, unabridged
	)
	for _, tc := range []struct {
		name  string
		books []Book
		want  string
		size  int
	}{
		{"reported: a shared ASIN, 5h57m vs 7h13m, other narrators", []Book{
			{RelPath: "Last Gunfighter/The Burning [Dramatized Adaptation]", Title: "The Burning [Dramatized Adaptation]",
				Author: "William W. Johnstone", Narrator: "full cast", ASIN: "B00X", Duration: h57},
			{RelPath: "Last Gunfighter/The Burning", Title: "The Burning", Author: "William W. Johnstone",
				Narrator: "George Guidall", ASIN: "B00X", Duration: h13},
		}, dupIDLengthDiffers, 2},
		{"a shared ASIN of matching lengths", []Book{
			{RelPath: "a", Title: "One title", Author: "A", ASIN: "B01", Duration: 36000},
			{RelPath: "b", Title: "Another title", Author: "B", ASIN: "b01", Duration: 36030},
		}, dupSameID, 2},
		{"a shared ISBN of matching lengths", []Book{
			{RelPath: "a", Title: "One", Author: "A", ISBN: "9780000000002", Duration: 36000},
			{RelPath: "b", Title: "Two", Author: "B", ISBN: "9780000000002", Duration: 36000},
		}, dupSameID, 2},
		{"a shared ASIN, both lengths unknown", []Book{
			{RelPath: "a", Title: "One", ASIN: "B02"},
			{RelPath: "b", Title: "Two", ASIN: "B02"},
		}, dupSameID, 2},
		{"a shared ASIN, one length unknown (no evidence they differ)", []Book{
			{RelPath: "a", Title: "One", ASIN: "B03"},
			{RelPath: "b", Title: "Two", ASIN: "B03", Duration: 36000},
		}, dupSameID, 2},
		// Each within the tolerance of the next, but not the first of the last.
		{"the shortest and longest of a group compared", []Book{
			{RelPath: "a", Title: "One", ASIN: "B04", Duration: 6000},
			{RelPath: "b", Title: "Two", ASIN: "B04", Duration: 6100},
			{RelPath: "c", Title: "Three", ASIN: "B04", Duration: 6200},
		}, dupIDLengthDiffers, 3},
		{"author/title/narrator of matching lengths", []Book{
			{RelPath: "a", Title: "Dune", Author: "Frank Herbert", Duration: 36000},
			{RelPath: "b", Title: "Dune", Author: "Frank Herbert", Duration: 36020},
		}, dupSameBook, 2},
		{"a shared ASIN outranks author/title/narrator", []Book{
			{RelPath: "a", Title: "Dune", Author: "Frank Herbert", ASIN: "B05", Duration: 36000},
			{RelPath: "b", Title: "Dune rip", Author: "X", ASIN: "B05", Duration: 36010},
			{RelPath: "c", Title: "Dune rip", Author: "X", Duration: 36020},
		}, dupSameID, 3},
		{"identical audio outranks a shared ASIN", []Book{
			{RelPath: "a", Title: "One", ASIN: "B06", ContentHash: "h", Size: 10, Duration: 36000},
			{RelPath: "b", Title: "Two", ASIN: "B06", ContentHash: "h", Size: 10, Duration: 36000},
			{RelPath: "c", Title: "Three", ASIN: "B06", ContentHash: "h", Size: 10, Duration: 36030},
		}, dupSameFiles, 3},
		// ADMIN-04: two identical copies and a third the ASIN joins: not every
		// copy is identical audio, so the group says what joins them all.
		{"identical audio in part is not identical copies", []Book{
			{RelPath: "a", Title: "One", ASIN: "B09", ContentHash: "h", Size: 10, Duration: 36000},
			{RelPath: "b", Title: "Two", ASIN: "B09", ContentHash: "h", Size: 10, Duration: 36000},
			{RelPath: "c", Title: "Three", ASIN: "B09", Duration: 36030},
		}, dupSameID, 3},
		{"identical audio in part, the rest by author/title/narrator", []Book{
			{RelPath: "a", Title: "Dune", Author: "Frank Herbert", ContentHash: "h", Size: 10, Duration: 36000},
			{RelPath: "b", Title: "Dune", Author: "Frank Herbert", ContentHash: "h", Size: 10, Duration: 36000},
			{RelPath: "c", Title: "Dune", Author: "Frank Herbert", ContentHash: "g", Size: 12, Duration: 36020},
		}, dupSameBook, 3},
		// The third shares the copies' ASIN at another length: a different recording
		// in the group, so it is never worded as identical copies.
		{"different lengths outrank identical audio", []Book{
			{RelPath: "a", Title: "One", ContentHash: "h", Size: 10, Duration: 36000},
			{RelPath: "b", Title: "Two", ASIN: "B07", ContentHash: "h", Size: 10, Duration: 36000},
			{RelPath: "c", Title: "Three", ASIN: "B07", Duration: 20000},
		}, dupIDLengthDiffers, 3},
		// A book of unknown length sharing an ASIN with a 10 h book and an ISBN with a
		// 5 h one: the lengths are the group's, so the two never read as copies.
		{"an unknown length doesn't bridge two lengths into copies", []Book{
			{RelPath: "a", Title: "One", ASIN: "B08", Duration: 36000},
			{RelPath: "b", Title: "Two", ASIN: "B08", ISBN: "9780000000008"},
			{RelPath: "c", Title: "Three", ISBN: "9780000000008", Duration: 18000},
		}, dupIDLengthDiffers, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, ctx := newTestCatalog(t)
			lib, _ := c.CreateLibrary(ctx, Library{Name: "L", Root: "/tmp/l"})
			for _, b := range tc.books {
				b.LibraryID = lib.ID
				if _, err := c.UpsertBook(ctx, &b); err != nil {
					t.Fatal(err)
				}
			}
			groups, err := c.DuplicateGroups(ctx, lib.ID, false, false)
			if err != nil {
				t.Fatal(err)
			}
			if len(groups) != 1 || len(groups[0].Books) != tc.size || groups[0].Reason != tc.want {
				t.Fatalf("groups = %+v, want one of %d with reason %s", groups, tc.size, tc.want)
			}
		})
	}
}

func TestLibraryScanSettings(t *testing.T) {
	t.Parallel()
	c, ctx := newTestCatalog(t)
	lib, err := c.CreateLibrary(ctx, Library{Name: "L", Root: "/tmp/l", ScanSchedule: "every:6h", IgnorePatterns: []string{"*.tmp", "Extras/"}})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := c.GetLibrary(ctx, lib.ID)
	if got.ScanSchedule != "every:6h" || len(got.IgnorePatterns) != 2 || got.IgnorePatterns[1] != "Extras/" {
		t.Fatalf("library = %+v", got)
	}
	// A patch that leaves the settings out keeps them; an empty list clears.
	updated, _, _ := c.UpdateLibrary(ctx, lib.ID, LibraryPatch{Name: "Renamed"})
	if updated.ScanSchedule != "every:6h" || len(updated.IgnorePatterns) != 2 {
		t.Fatalf("a rename lost the settings: %+v", updated)
	}
	off, none := "", []string{}
	updated, _, _ = c.UpdateLibrary(ctx, lib.ID, LibraryPatch{ScanSchedule: &off, IgnorePatterns: &none})
	if updated.ScanSchedule != "" || len(updated.IgnorePatterns) != 0 {
		t.Fatalf("clearing the settings: %+v", updated)
	}
	if l, _ := c.GetLibrary(ctx, lib.ID); len(l.IgnorePatterns) != 0 || l.IgnorePatterns == nil {
		t.Fatalf("stored = %#v, want an empty list", l.IgnorePatterns)
	}
}

// A folder an admin set to "one book" (the suspect category's own fix) leaves the
// suspect count and list.
func TestSuspectSettledByBookOverride(t *testing.T) {
	t.Parallel()
	c, ctx := newTestCatalog(t)
	lib, _ := c.CreateLibrary(ctx, Library{Name: "L", Root: "/tmp/l"})
	issueBooks(t, c, lib.ID)
	if err := c.SetFolderOverride(ctx, lib.ID, "suspect", OverrideBook); err != nil {
		t.Fatal(err)
	}
	counts, err := c.IssueCounts(ctx, []string{IssueSuspect})
	if err != nil {
		t.Fatal(err)
	}
	page, err := c.ListAdminBooks(ctx, AdminListOptions{Filter: BookFilter{Issue: IssueSuspect}})
	if err != nil {
		t.Fatal(err)
	}
	if counts[0].Count != 0 || len(page.Books) != 0 {
		t.Fatalf("suspect after a book override: count %d, list %+v", counts[0].Count, page.Books)
	}
}

// A copy of unknown length doesn't join an abridged and an unabridged edition,
// and the ignored view lists only ignored groups.
func TestDuplicateLengthsAndIgnoredView(t *testing.T) {
	t.Parallel()
	c, ctx := newTestCatalog(t)
	lib, _ := c.CreateLibrary(ctx, Library{Name: "L", Root: "/tmp/l"})
	uid := seedUser(t, c, ctx)
	for _, b := range []*Book{
		{LibraryID: lib.ID, RelPath: "full", Title: "Dune", Author: "Frank Herbert", Duration: 75000},
		{LibraryID: lib.ID, RelPath: "unknown", Title: "Dune", Author: "Frank Herbert"},
		{LibraryID: lib.ID, RelPath: "abridged", Title: "Dune", Author: "Frank Herbert", Duration: 20000},
		{LibraryID: lib.ID, RelPath: "a1", Title: "Emma", Author: "Jane Austen", Duration: 1000},
		{LibraryID: lib.ID, RelPath: "a2", Title: "Emma", Author: "Jane Austen", Duration: 1010},
	} {
		if _, err := c.UpsertBook(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	groups, _ := c.DuplicateGroups(ctx, 0, false, false)
	if len(groups) != 1 || groups[0].Books[0].Title != "Emma" {
		t.Fatalf("groups = %+v, want only Emma", groups)
	}
	if err := c.IgnoreIssue(ctx, IssueDuplicate, []Ref{{LibraryID: lib.ID, Path: "a1"}, {LibraryID: lib.ID, Path: "a2"}}, uid); err != nil {
		t.Fatal(err)
	}
	if open, _ := c.DuplicateGroups(ctx, 0, false, false); len(open) != 0 {
		t.Fatalf("open groups = %+v", open)
	}
	if ign, _ := c.DuplicateGroups(ctx, 0, true, false); len(ign) != 1 || !ign[0].Ignored {
		t.Fatalf("ignored groups = %+v", ign)
	}
}

// TestIssueUnknownASIN (server#370): a book whose own ASIN the unknown-ASIN
// report found unknown is listed (any case or white space padding the ASIN, as
// match.NormalizeASIN trims it: a tab and a no-break space too, server#413; an
// ISBN of white space is none), with an ISBN beside it too (a lookup asks by
// the ASIN alone, so /meta never tries the ISBN: server#392), and leaves once
// it is known, a match is recorded or a community ASIN replaces it. A book with
// an ASIN the report never looked up or found known is not.
func TestIssueUnknownASIN(t *testing.T) {
	t.Parallel()
	c, ctx := newTestCatalog(t)
	lib, _ := c.CreateLibrary(ctx, Library{Name: "L", Root: "/tmp/l"})
	for _, b := range []*Book{
		{RelPath: "unknown", Title: "Unknown", ASIN: "\t b0unknown1\u00a0"},
		{RelPath: "blank isbn", Title: "Blank ISBN", ASIN: "B0UNKNOWN5", ISBN: "\t"},
		{RelPath: "isbn too", Title: "ISBN too", ASIN: "B0UNKNOWN2", ISBN: "9780000000001"},
		{RelPath: "known", Title: "Known", ASIN: "B0KNOWN001"},
		{RelPath: "unchecked", Title: "Unchecked", ASIN: "B0NEVER001"},
		{RelPath: "no asin", Title: "No ASIN"},
		{RelPath: "matched", Title: "Matched", ASIN: "B0UNKNOWN3"},
		{RelPath: "community", Title: "Community", ASIN: "B0UNKNOWN4"},
	} {
		b.LibraryID = lib.ID
		if _, err := c.UpsertBook(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.SaveASINChecks(ctx, []ASINCheck{
		{ASIN: "B0UNKNOWN1", Unknown: true}, {ASIN: "B0UNKNOWN2", Unknown: true}, {ASIN: "B0KNOWN001"},
		{ASIN: "B0UNKNOWN3", Unknown: true}, {ASIN: "B0UNKNOWN4", Unknown: true}, {ASIN: "B0UNKNOWN5", Unknown: true},
	}, "2026-11-14T00:00:00.000Z"); err != nil {
		t.Fatal(err)
	}
	listed := func() []string {
		t.Helper()
		out := listAll(t, c, ctx, AdminListOptions{Filter: BookFilter{Issue: IssueUnknownASIN}})
		slices.Sort(out)
		return out
	}
	if got, want := listed(), []string{"blank isbn", "community", "isbn too", "matched", "unknown"}; !slices.Equal(got, want) {
		t.Fatalf("listed = %v, want %v", got, want)
	}
	counts, err := c.IssueCounts(ctx, []string{IssueUnknownASIN, IssueUnmatched})
	if err != nil {
		t.Fatal(err)
	}
	if counts[0].Count != 5 || counts[1].Count != 1 {
		t.Fatalf("counts = %+v, want 5 unknown ASINs and 1 unmatched (still counted as matched)", counts)
	}

	// A hand match records the work; a community ASIN is one the community knows.
	if err := c.EditBook(ctx, lib.ID, "matched", BookEdit{
		Match: &MatchAnchor{WorkID: "the-work"}, Source: SourceCommunity,
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.EditBook(ctx, lib.ID, "community", BookEdit{
		Set: map[string]string{FieldASIN: "B0UNKNOWN4"}, Source: SourceCommunity,
	}); err != nil {
		t.Fatal(err)
	}
	if got, want := listed(), []string{"blank isbn", "isbn too", "unknown"}; !slices.Equal(got, want) {
		t.Fatalf("after the matches: listed = %v, want %v", got, want)
	}
	// A later lookup that finds it known settles it too.
	if err := c.SaveASINChecks(ctx, []ASINCheck{{ASIN: "B0UNKNOWN1"}}, "2026-11-15T00:00:00.000Z"); err != nil {
		t.Fatal(err)
	}
	if got, want := listed(), []string{"blank isbn", "isbn too"}; !slices.Equal(got, want) {
		t.Fatalf("after the ASIN became known: listed = %v, want %v", got, want)
	}
}
