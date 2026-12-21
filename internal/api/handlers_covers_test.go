package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/testwait"
)

func testImage(t *testing.T, w, h int, asPNG bool) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	var buf bytes.Buffer
	var err error
	if asPNG {
		err = png.Encode(&buf, img)
	} else {
		err = jpeg.Encode(&buf, img, nil)
	}
	if err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// seedCovers indexes four books in a fresh library: one with a sidecar image, one
// that gets a custom cover, one with no art at all, and one whose recorded sidecar
// path escapes the library root.
func seedCovers(t *testing.T, e *testEnv) (libID int64, root string) {
	t.Helper()
	ctx := context.Background()
	root = t.TempDir()
	for _, dir := range []string{"Sidecar", "Custom", "Bare", "Escape"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
		// An "audio" file with no tags: no embedded art.
		if err := os.WriteFile(filepath.Join(root, dir, "book.m4b"), []byte("not really audio"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "Sidecar", "cover.jpg"), testImage(t, 800, 800, false), 0o644); err != nil {
		t.Fatal(err)
	}
	lib, err := e.cat.CreateLibrary(ctx, catalog.Library{Name: "Main", Root: root})
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range []*catalog.Book{
		{RelPath: "Sidecar", CoverPath: "Sidecar/cover.jpg"},
		{RelPath: "Custom"},
		{RelPath: "Bare"},
		{RelPath: "Escape", CoverPath: "../../../../etc/passwd"},
	} {
		b.LibraryID, b.IsFolder, b.Title, b.Format = lib.ID, true, b.RelPath, "m4b"
		b.Files = []catalog.BookFile{{RelPath: b.RelPath + "/book.m4b", Seq: 1}}
		if _, err := e.cat.UpsertBook(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.cat.SetCover(ctx, lib.ID, "Custom", testImage(t, 1000, 500, true), e.adminID, catalog.SourceEdited); err != nil {
		t.Fatal(err)
	}
	return lib.ID, root
}

func coversBody(libID int64, size int, paths ...string) string {
	refs := make([]string, len(paths))
	for i, p := range paths {
		refs[i] = `{"library_id":` + strconv.FormatInt(libID, 10) + `,"path":` + strconv.Quote(p) + `}`
	}
	body := `{"books":[` + strings.Join(refs, ",") + `]`
	if size != 0 {
		body += `,"size":` + strconv.Itoa(size)
	}
	return body + "}"
}

func postCovers(t *testing.T, e *testEnv, tok, body string) []coverThumb {
	t.Helper()
	resp, out := e.do(t, "POST", "/api/v1/admin/covers", tok, body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("covers = %d %s", resp.StatusCode, out)
	}
	var got struct{ Covers []coverThumb }
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	return got.Covers
}

// thumbSize decodes a returned data: URL and reports its pixel size.
func thumbSize(t *testing.T, dataURL string) (int, int) {
	t.Helper()
	raw, ok := strings.CutPrefix(dataURL, "data:image/jpeg;base64,")
	if !ok {
		t.Fatalf("not a JPEG data URL: %.40q", dataURL)
	}
	data, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	return cfg.Width, cfg.Height
}

func TestAdminCoversRequireAdmin(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	adminTok, memberTok, _ := adminAndMember(t, e)
	libID, _ := seedCovers(t, e)
	body := coversBody(libID, 0, "Sidecar")
	if resp, _ := e.do(t, "POST", "/api/v1/admin/covers", "", body); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous = %d, want 401", resp.StatusCode)
	}
	if resp, out := e.do(t, "POST", "/api/v1/admin/covers", memberTok, body); resp.StatusCode != http.StatusForbidden || strings.Contains(out, "data:") {
		t.Fatalf("member = %d %s, want 403 with no art", resp.StatusCode, out)
	}
	if got := postCovers(t, e, adminTok, body); got[0].Data == "" {
		t.Fatal("admin got no thumbnail")
	}
}

// TestAdminCovers: thumbnails come back in request order, scaled to the size, for
// sidecar and custom art; a book without art, an unknown library and a path no book
// is at are empty entries, not errors.
func TestAdminCovers(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	adminTok, _, _ := adminAndMember(t, e)
	libID, _ := seedCovers(t, e)
	got := postCovers(t, e, adminTok, coversBody(libID, 160, "Sidecar", "Custom", "Bare", "Nope"))
	if len(got) != 4 || got[0].Path != "Sidecar" || got[3].Path != "Nope" || got[0].LibraryID != libID {
		t.Fatalf("covers = %+v", got)
	}
	if w, h := thumbSize(t, got[0].Data); w != 160 || h != 160 {
		t.Fatalf("sidecar thumb = %dx%d, want 160x160", w, h)
	}
	if w, h := thumbSize(t, got[1].Data); w != 160 || h != 80 {
		t.Fatalf("custom thumb = %dx%d, want 160x80 (aspect kept)", w, h)
	}
	if got[2].Data != "" || got[3].Data != "" {
		t.Fatalf("bare/missing = %q %q, want empty", got[2].Data, got[3].Data)
	}
	// Each thumbnail names the cover_version its row has after the request (the
	// console keeps it under that one), the sidecar's too, whose first thumbnail
	// moved the row's version to the art's own.
	for i, path := range []string{"Sidecar", "Custom"} {
		b, err := e.cat.GetBookByPath(context.Background(), libID, path)
		if err != nil || got[i].Version == "" || got[i].Version != b.CoverVersion {
			t.Fatalf("%s version = %q, row's %q (%v)", path, got[i].Version, b.CoverVersion, err)
		}
	}
	if got[2].Version != "" {
		t.Fatalf("bare version = %q, want none", got[2].Version)
	}
	other := postCovers(t, e, adminTok, coversBody(libID+99, 0, "Sidecar"))
	if other[0].Data != "" {
		t.Fatal("an unknown library returned art")
	}
	// The default size is 320; a table row's 96 is one of the sizes.
	if w, _ := thumbSize(t, postCovers(t, e, adminTok, coversBody(libID, 0, "Sidecar"))[0].Data); w != 320 {
		t.Fatalf("default thumb width = %d, want 320", w)
	}
	if w, h := thumbSize(t, postCovers(t, e, adminTok, coversBody(libID, 96, "Sidecar"))[0].Data); w != 96 || h != 96 {
		t.Fatalf("small thumb = %dx%d, want 96x96", w, h)
	}
}

// A sidecar path outside the library root (a crafted or stale record) is never
// read: SafeJoin refuses it, and the book reads as having no art.
func TestAdminCoversRefuseEscapingSidecar(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	adminTok, _, _ := adminAndMember(t, e)
	libID, _ := seedCovers(t, e)
	if got := postCovers(t, e, adminTok, coversBody(libID, 0, "Escape", "../../etc")); got[0].Data != "" || got[1].Data != "" {
		t.Fatalf("escaping paths returned art: %+v", got)
	}
}

// A replaced cover is a new cache key: the next request sees the new art, not the
// cached thumbnail of the old one.
func TestAdminCoversFollowChangedArt(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	adminTok, _, _ := adminAndMember(t, e)
	libID, root := seedCovers(t, e)
	body := coversBody(libID, 0, "Sidecar", "Custom")
	first := postCovers(t, e, adminTok, body)

	sidecar := filepath.Join(root, "Sidecar", "cover.jpg")
	if err := os.WriteFile(sidecar, testImage(t, 400, 200, false), 0o644); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(sidecar, later, later); err != nil {
		t.Fatal(err)
	}
	if err := e.cat.SetCover(context.Background(), libID, "Custom", testImage(t, 200, 400, true), e.adminID, catalog.SourceEdited); err != nil {
		t.Fatal(err)
	}
	second := postCovers(t, e, adminTok, body)
	if w, h := thumbSize(t, second[0].Data); w != 320 || h != 160 {
		t.Fatalf("changed sidecar thumb = %dx%d, want 320x160", w, h)
	}
	if second[1].Data == first[1].Data {
		t.Fatal("replaced custom cover still served the old thumbnail")
	}
	if w, h := thumbSize(t, second[1].Data); w != 160 || h != 320 {
		t.Fatalf("new custom thumb = %dx%d, want 160x320", w, h)
	}
}

func TestAdminCoversValidation(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	adminTok, _, _ := adminAndMember(t, e)
	libID, _ := seedCovers(t, e)
	many := make([]string, maxCoverBatch+1)
	for i := range many {
		many[i] = "Sidecar"
	}
	for name, tc := range map[string]struct {
		body, code string
	}{
		"empty":    {`{"books":[]}`, ""},
		"too many": {coversBody(libID, 0, many...), codeTooLarge},
		"bad size": {coversBody(libID, 999, "Sidecar"), ""},
		"not json": {`nope`, ""},
	} {
		resp, out := e.do(t, "POST", "/api/v1/admin/covers", adminTok, tc.body)
		if resp.StatusCode != http.StatusBadRequest || (tc.code != "" && !strings.Contains(out, `"code":"`+tc.code+`"`)) {
			t.Errorf("%s: %d %s, want 400 %s", name, resp.StatusCode, out, tc.code)
		}
	}
}

// A sidecar over maxSidecarBytes is no art, and that is remembered: it stays
// oversized, so it must not be re-read on every page of covers.
func TestAdminCoversOversizedSidecarCached(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	adminTok, _, _ := adminAndMember(t, e)
	libID, root := seedCovers(t, e)
	sidecar := filepath.Join(root, "Sidecar", "cover.jpg")
	if err := os.Truncate(sidecar, maxSidecarBytes+1); err != nil {
		t.Fatal(err)
	}
	if got := postCovers(t, e, adminTok, coversBody(libID, 0, "Sidecar")); got[0].Data != "" {
		t.Fatal("an oversized sidecar returned art")
	}
	fi, err := os.Stat(sidecar)
	if err != nil {
		t.Fatal(err)
	}
	key := strconv.FormatInt(libID, 10) + "\x00Sidecar\x00" + strconv.Itoa(defaultThumbSize) +
		"\x00" + fmt.Sprintf("s%d-%d", fi.Size(), fi.ModTime().UnixNano())
	if v, ok := e.api.thumbs.Get(key); !ok || v != nil {
		t.Fatalf("oversized sidecar cache entry = %d bytes, %v; want a cached no-art entry", len(v), ok)
	}
}

// A cover slow to read doesn't hold the batch (server#225): the answer goes
// after coverBatchWait with the covers made and that one pending, and asking
// for it again while its read is still going waits on that read rather than
// starting a second one, then answers it.
func TestAdminCoversSlowCoverPending(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	adminTok, _, _ := adminAndMember(t, e)
	libID, _ := seedCovers(t, e)
	e.api.coverBatchWait = 50 * time.Millisecond
	srcs, err := e.cat.CoverSources(context.Background(), libID, []string{"Custom"})
	if err != nil {
		t.Fatal(err)
	}
	key := thumbKey(libID, "Custom", 160, catalog.CustomArtVersion(srcs["Custom"].CustomAt))
	// A read of the custom cover already going, that doesn't answer yet.
	read, lead, _ := e.api.libraryThumbs.join(key, "", true)
	if !lead {
		t.Fatal("the held read isn't the first")
	}
	read.jpg = testImage(t, 160, 80, false)
	finish := sync.OnceFunc(func() {
		e.api.thumbs.Put(key, read.jpg)
		e.api.libraryThumbs.finish(key, "", read, false)
	})
	defer finish()

	// A cold sidecar or the check for embedded art can also be pending on a
	// busy runner. Keep the custom read held until both other results arrive.
	var asks int
	testwait.Eventually(t, "the sidecar and bare book to finish while the custom cover is held", 5*time.Second, func() bool {
		got := postCovers(t, e, adminTok, coversBody(libID, 160, "Sidecar", "Custom", "Bare"))
		asks++
		if got[1].Data != "" || !got[1].Pending {
			t.Fatalf("held cover pending = %v, data length = %d", got[1].Pending, len(got[1].Data))
		}
		if got[0].Pending || got[2].Pending {
			return false
		}
		if got[0].Data == "" || got[2].Data != "" {
			t.Fatalf("sidecar and bare book data lengths = %d, %d", len(got[0].Data), len(got[2].Data))
		}
		return true
	})
	// Asked again while the read is still going: pending again, waiting on
	// that read along with every earlier ask.
	if again := postCovers(t, e, adminTok, coversBody(libID, 160, "Custom")); again[0].Data != "" || !again[0].Pending {
		t.Fatalf("asked again = %+v, want pending", again[0])
	}
	testwait.Eventually(t, "every ask to join the held read", 5*time.Second, func() bool {
		e.api.libraryThumbs.mu.Lock()
		defer e.api.libraryThumbs.mu.Unlock()
		return read.waiters == asks+1
	})
	finish()
	testwait.Eventually(t, "the custom cover to return its thumbnail", 5*time.Second, func() bool {
		got := postCovers(t, e, adminTok, coversBody(libID, 160, "Custom"))[0]
		if got.Pending {
			return false
		}
		if got.Data != jpegDataURL(read.jpg) {
			t.Fatal("the finished read returned a different thumbnail")
		}
		return true
	})
}

// panicArt is art in a format whose decoder panics, panicHeaderArt in one that
// panics on its header already.
const (
	panicArt       = "PANIC-ART"
	panicHeaderArt = "PANIC-HEADER-ART"
)

func init() {
	decode := func(io.Reader) (image.Image, error) { panic("decoder") }
	image.RegisterFormat("panic-art", panicArt, decode,
		func(io.Reader) (image.Config, error) { return image.Config{Width: 400, Height: 400}, nil })
	image.RegisterFormat("panic-header-art", panicHeaderArt, decode, func(io.Reader) (image.Config, error) { panic("header") })
}

// A cover whose decoder panics is a cover that can't be decoded, in both of the
// console's batches and the background colour pass: they decode on goroutines
// net/http doesn't recover, where the panic would end the server.
func TestCoverDecoderPanicIsNoArt(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	tok, _, _ := adminAndMember(t, e)
	libID, root := seedCovers(t, e)
	if err := os.WriteFile(filepath.Join(root, "Sidecar", "cover.jpg"), []byte(panicArt), 0o644); err != nil {
		t.Fatal(err)
	}
	got := postCovers(t, e, tok, coversBody(libID, 160, "Sidecar", "Custom"))
	if got[0].Data != "" || got[0].Pending || got[1].Data == "" {
		t.Fatalf("covers = %+v, want no art for the first and the second's thumbnail", got)
	}

	ctx := context.Background()
	srcs, err := e.cat.CoverSources(ctx, libID, []string{"Sidecar"})
	if err != nil {
		t.Fatal(err)
	}
	lib := &catalog.Library{ID: libID, Root: root}
	rec, err := e.api.colorCover(ctx, lib, catalog.CoverColorDue{Ref: catalog.Ref{LibraryID: libID, Path: "Sidecar"}, Source: srcs["Sidecar"]})
	if err != nil || rec.Color.Bg != "" || rec.Path != "Sidecar" {
		t.Fatalf("colour pass = %+v, %v; want the book recorded with no colour", rec, err)
	}

	m := newMetaCoverEnv(t, true)
	mtok, _, _ := adminAndMember(t, m.testEnv)
	m.api.fetchCover = func(ctx context.Context, url string, limit int64) ([]byte, error) {
		if strings.HasSuffix(url, "/panic") {
			return []byte(panicArt), nil
		}
		return loopbackFetch(ctx, url, limit)
	}
	resp, body := m.do(t, "POST", "/api/v1/admin/meta/covers", mtok,
		`{"urls":["`+m.host+`/panic","`+m.host+`/small.jpg"],"size":160}`)
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(body, `{"covers":["","data:image/jpeg;base64,`) {
		t.Fatalf("community covers = %d %.80s, want \"\" then a thumbnail", resp.StatusCode, body)
	}
}

// A community cover being kept whose header panics its decoder is refused as no
// image, and the panic is logged with its stack: nothing else would tell of it.
func TestKeepableCoverLogsAHeaderPanic(t *testing.T) {
	t.Parallel()
	var logs bytes.Buffer
	a := &API{log: slog.New(slog.NewTextHandler(&logs, nil))}
	if _, err := a.keepableCover(t.Context(), []byte(panicHeaderArt), "https://covers.example.org/a"); !errors.Is(err, catalog.ErrUnsupportedImage) {
		t.Fatalf("keepableCover = %v, want ErrUnsupportedImage", err)
	}
	if out := logs.String(); !strings.Contains(out, "level=ERROR") || !strings.Contains(out, "panicked: header") || !strings.Contains(out, "stack=") {
		t.Fatalf("logged %q, want the decoder's panic with its stack", out)
	}
	logs.Reset()
	if _, err := a.keepableCover(t.Context(), []byte("<html>"), "https://covers.example.org/b"); !errors.Is(err, catalog.ErrUnsupportedImage) || logs.Len() != 0 {
		t.Fatalf("keepableCover(a page) = %v, logged %q; want ErrUnsupportedImage and nothing at info", err, logs.String())
	}
}
