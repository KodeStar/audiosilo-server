package toolfetch

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

func discard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// Linux and Windows fetch BtbN's newest build of the pinned release branch
// (n8.1, whose -version the in-process probe knows), never master.
func TestSpecForBtbNAssets(t *testing.T) {
	t.Parallel()
	const base = "https://github.com/BtbN/FFmpeg-Builds/releases/download/latest/"
	for platform, want := range map[string]spec{
		"linux/amd64": {combinedURL: base + "ffmpeg-n8.1-latest-linux64-lgpl-8.1.tar.xz", combinedKind: "tar.xz",
			masterURL: base + "ffmpeg-master-latest-linux64-lgpl.tar.xz"},
		"linux/arm64": {combinedURL: base + "ffmpeg-n8.1-latest-linuxarm64-lgpl-8.1.tar.xz", combinedKind: "tar.xz",
			masterURL: base + "ffmpeg-master-latest-linuxarm64-lgpl.tar.xz"},
		"windows/amd64": {combinedURL: base + "ffmpeg-n8.1-latest-win64-lgpl-8.1.zip", combinedKind: "zip",
			masterURL: base + "ffmpeg-master-latest-win64-lgpl.zip"},
		"windows/arm64": {combinedURL: base + "ffmpeg-n8.1-latest-winarm64-lgpl-8.1.zip", combinedKind: "zip",
			masterURL: base + "ffmpeg-master-latest-winarm64-lgpl.zip"},
	} {
		goos, goarch, _ := strings.Cut(platform, "/")
		if got, ok := specFor(goos, goarch); !ok || got != want {
			t.Errorf("specFor(%s) = %+v, want %+v", platform, got, want)
		}
		if got, _ := specFor(goos, goarch); strings.Contains(got.combinedURL, "master") {
			t.Errorf("specFor(%s) fetches master: %s", platform, got.combinedURL)
		}
	}
}

// macOS fetches a native release build of the probe's branch per architecture
// from Martin Riedl's build server, each tool's zip pinned by its SHA-256
// (server#622: evermeet.cx's download API answers 410).
func TestSpecForMacPins(t *testing.T) {
	t.Parallel()
	for _, arch := range []string{"amd64", "arm64"} {
		s, ok := specFor("darwin", arch)
		if !ok || s.combinedURL != "" {
			t.Fatalf("specFor(darwin/%s) = %+v, %t; want per-tool zips", arch, s, ok)
		}
		for _, u := range []struct{ url, tool, sum string }{{s.ffmpegURL, "ffmpeg", s.ffmpegSHA256}, {s.ffprobeURL, "ffprobe", s.ffprobeSHA256}} {
			if !strings.HasPrefix(u.url, "https://") || !strings.HasPrefix(u.url, macBuilds+arch+"/") ||
				!strings.Contains(u.url, "_"+btbnBranch+".") || !strings.HasSuffix(u.url, "/"+u.tool+".zip") {
				t.Errorf("darwin/%s %s URL = %s, want the pinned %s build", arch, u.tool, u.url, btbnBranch)
			}
			if b, err := hex.DecodeString(u.sum); err != nil || len(b) != sha256.Size {
				t.Errorf("darwin/%s %s pin = %q, want a SHA-256", arch, u.tool, u.sum)
			}
		}
	}
}

func TestSpecFor(t *testing.T) {
	t.Parallel()
	for _, p := range []struct{ os, arch string }{
		{"linux", "amd64"}, {"linux", "arm64"},
		{"windows", "amd64"}, {"windows", "arm64"},
		{"darwin", "amd64"}, {"darwin", "arm64"},
	} {
		if _, ok := specFor(p.os, p.arch); !ok {
			t.Errorf("specFor(%s/%s) ok=false, want a source", p.os, p.arch)
		}
	}
	if _, ok := specFor("plan9", "mips"); ok {
		t.Error("specFor(unsupported) ok=true, want false")
	}
}

func TestCached(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if fm, fp := Cached(dir); fm != "" || fp != "" {
		t.Fatalf("empty dir: Cached=%q,%q want empty", fm, fp)
	}
	// Create both tools and confirm they're detected.
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if err := os.WriteFile(filepath.Join(dir, binName(tool)), []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	fm, fp := Cached(dir)
	if fm == "" || fp == "" {
		t.Fatalf("Cached after writing tools = %q,%q want both set", fm, fp)
	}
}

// Ensure must short-circuit (no download) when both tools are already cached.
func TestEnsureUsesCache(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("the cached stubs are shell scripts")
	}
	dir := t.TempDir()
	// Stubs that pass Ensure's `-version` self-check: one that fails it is
	// discarded and re-downloaded, so the test would fetch a real build.
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		writeScript(t, filepath.Join(dir, binName(tool)), "#!/bin/sh\nexit 0\n")
	}
	fm, fp := Ensure(context.Background(), dir, discard())
	if fm != filepath.Join(dir, binName("ffmpeg")) || fp != filepath.Join(dir, binName("ffprobe")) {
		t.Fatalf("Ensure with cache = %q,%q want the cached paths", fm, fp)
	}
}

// buildZip is a zip of entries (name to body).
func buildZip(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, body); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// extractZip must pull only ffmpeg/ffprobe (by basename, from any subdir) and mark
// them executable, ignoring everything else - and never escape destDir.
func TestExtractZip(t *testing.T) {
	t.Parallel()
	zipped := buildZip(t, map[string]string{
		"ffmpeg-build/bin/" + binName("ffmpeg"):  "FFMPEG",
		"ffmpeg-build/bin/" + binName("ffprobe"): "FFPROBE",
		"ffmpeg-build/README.txt":                "ignore me",
	})

	dir := t.TempDir()
	if err := extractZip(bytes.NewReader(zipped), "", dir); err != nil {
		t.Fatalf("extractZip: %v", err)
	}

	for tool, want := range map[string]string{"ffmpeg": "FFMPEG", "ffprobe": "FFPROBE"} {
		p := filepath.Join(dir, binName(tool))
		got, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("expected %s extracted: %v", tool, err)
		}
		if string(got) != want {
			t.Errorf("%s body = %q, want %q", tool, got, want)
		}
		if info, _ := os.Stat(p); info.Mode().Perm()&0o100 == 0 {
			t.Errorf("%s is not executable (mode %v)", tool, info.Mode().Perm())
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "README.txt")); err == nil {
		t.Error("extractZip wrote a non-tool file")
	}
}

// A pinned zip extracts only when its SHA-256 matches; one that differs writes
// nothing.
func TestExtractZipChecksItsPin(t *testing.T) {
	t.Parallel()
	zipped := buildZip(t, map[string]string{binName("ffprobe"): "FFPROBE"})
	sum := sha256.Sum256(zipped)
	other := sha256.Sum256([]byte("another build"))
	refused := t.TempDir()
	if err := extractZip(bytes.NewReader(zipped), hex.EncodeToString(other[:]), refused); err == nil {
		t.Fatal("a zip that differs from its pin was extracted")
	}
	if entries, _ := os.ReadDir(refused); len(entries) != 0 {
		t.Fatalf("a refused zip wrote %d files", len(entries))
	}
	dir := t.TempDir()
	if err := extractZip(bytes.NewReader(zipped), hex.EncodeToString(sum[:]), dir); err != nil {
		t.Fatalf("a zip matching its pin: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, binName("ffprobe"))); err != nil || string(got) != "FFPROBE" {
		t.Fatalf("extracted ffprobe = %q, %v", got, err)
	}
}

func TestParseVersion(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"ffmpeg version 6.1.1-3ubuntu5 Copyright (c) 2000-2023 the FFmpeg developers\nbuilt with gcc": "6.1.1-3ubuntu5",
		"ffprobe version n7.0 Copyright": "n7.0",
		"something else entirely":        "",
		"":                               "",
	}
	for in, want := range cases {
		if got := parseVersion(in); got != want {
			t.Errorf("parseVersion(%q) = %q, want %q", in, got, want)
		}
	}
}

// writeStubs writes ffmpeg and ffprobe stubs into dir whose -version names
// version.
func writeStubs(t *testing.T, dir, version string) {
	t.Helper()
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		writeScript(t, filepath.Join(dir, binName(tool)), "#!/bin/sh\necho '"+tool+" version "+version+" Copyright (c) 2007-2026'\n")
	}
}

// writeScript writes an executable script at path holding syscall.ForkLock,
// so no exec another parallel test forks meanwhile inherits the file still open
// for writing; this test's own exec of it would otherwise fail with ETXTBSY
// ("text file busy", golang/go#22315) on Linux.
func writeScript(t *testing.T, path, body string) {
	t.Helper()
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

// A cached master build (an older server's download, which turns the
// in-process probe off) is replaced by the pinned branch's on Linux and
// Windows without blocking start-up: the master build serves this run, the
// release build is fetched in the background and swapped in at the next start.
// A failed fetch keeps the master build and isn't retried within 24 h; a
// release build or another platform's source is left as it is (server#269).
func TestEnsureReplacesCachedMaster(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("the cached stubs are shell scripts")
	}
	const (
		master  = "N-121510-g6e6a2b6f2c-20251028"
		release = "n8.1.3-25-g611cec792a-20261029"
	)
	for _, tc := range []struct {
		name, platform, cached string
		dlErr                  error
		wantDownloads          int
		wantNext               string // ffprobe's version at the next start
	}{
		{"master on linux", "linux/amd64", master, nil, 1, release},
		{"master on windows", "windows/arm64", master, nil, 1, release},
		{"master, download fails", "linux/amd64", master, errors.New("offline"), 1, master},
		{"release build", "linux/amd64", release, nil, 0, release},
		{"distribution build", "linux/amd64", "7.1.1-3ubuntu1", nil, 0, "7.1.1-3ubuntu1"},
		{"macOS master", "darwin/arm64", master, nil, 0, master},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			writeStubs(t, dir, tc.cached)
			downloads := 0
			dl := func(_ context.Context, s spec, into string) error {
				downloads++
				if !strings.Contains(s.combinedURL, "ffmpeg-n8.1-latest-") {
					t.Errorf("downloaded %q", s.combinedURL)
				}
				if into != filepath.Join(dir, stagedDir) {
					t.Errorf("downloaded into %q, want the staging dir", into)
				}
				if tc.dlErr != nil {
					return tc.dlErr
				}
				writeStubs(t, into, release)
				return nil
			}
			var pending []func()
			later := func(f func()) { pending = append(pending, f) }
			goos, goarch, _ := strings.Cut(tc.platform, "/")
			start := func(wantVersion string) {
				t.Helper()
				fm, fp := ensure(context.Background(), dir, discard(), goos, goarch, dl, later)
				if fm == "" || fp == "" {
					t.Fatalf("ensure = %q, %q, want both", fm, fp)
				}
				if v, err := Version(context.Background(), fp); err != nil || v != wantVersion {
					t.Fatalf("ffprobe version %q %v, want %q", v, err, wantVersion)
				}
			}

			// This start: the cached build, and no download before ensure returns.
			start(tc.cached)
			if downloads != 0 {
				t.Fatalf("%d downloads before ensure returned, want 0 (start-up never waits)", downloads)
			}
			for _, f := range pending {
				f()
			}
			pending = nil
			if downloads != tc.wantDownloads {
				t.Fatalf("%d background downloads, want %d", downloads, tc.wantDownloads)
			}

			// The next start swaps in the release build, or keeps the cached one.
			start(tc.wantNext)
			if _, err := os.Stat(filepath.Join(dir, stagedDir)); !os.IsNotExist(err) {
				t.Fatalf("staging dir still there after the next start: %v", err)
			}
			if tc.dlErr == nil {
				if len(pending) != 0 {
					t.Fatalf("another fetch after the swap")
				}
				return
			}
			// A failed fetch backs off: no retry within 24 h...
			if len(pending) != 0 {
				t.Fatalf("a retry within the back-off")
			}
			// ...and retries once the marker is older.
			old := time.Now().Add(-25 * time.Hour)
			if err := os.Chtimes(filepath.Join(dir, failedMarker), old, old); err != nil {
				t.Fatal(err)
			}
			start(master)
			if len(pending) != 1 {
				t.Fatalf("%d fetches after the back-off, want 1", len(pending))
			}
		})
	}
}

// A shutdown mid-fetch leaves no back-off marker, so the next start tries
// again; a staged build that fails its self-check is dropped, not swapped in.
func TestReleaseFetchCancelAndBadStage(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("the cached stubs are shell scripts")
	}
	dir := t.TempDir()
	writeStubs(t, dir, "N-1-g0")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s, _ := specFor("linux", "amd64")
	fetchRelease(ctx, dir, filepath.Join(dir, failedMarker), discard(), s, func(ctx context.Context, _ spec, _ string) error { return ctx.Err() })
	if _, err := os.Stat(filepath.Join(dir, failedMarker)); !os.IsNotExist(err) {
		t.Fatalf("marker after a cancelled fetch: %v", err)
	}

	next := filepath.Join(dir, stagedDir)
	if err := os.MkdirAll(next, 0o750); err != nil {
		t.Fatal(err)
	}
	writeScript(t, filepath.Join(next, binName("ffmpeg")), "#!/bin/sh\nexit 0\n")
	writeScript(t, filepath.Join(next, binName("ffprobe")), "#!/bin/sh\nexit 1\n")
	promoteStaged(context.Background(), dir, discard())
	if v, err := Version(context.Background(), filepath.Join(dir, binName("ffprobe"))); err != nil || v != "N-1-g0" {
		t.Fatalf("ffprobe after a bad stage %q %v, want the cached one", v, err)
	}
	if _, err := os.Stat(next); !os.IsNotExist(err) {
		t.Fatalf("bad stage kept: %v", err)
	}
}

// When BtbN no longer publishes the pinned branch (a 404), a host with no
// tools gets BtbN's master build rather than none; any other failure is not
// retried that way, and the background release fetch never falls back.
func TestEnsureFallsBackToMasterWhenThePinIsGone(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("the downloaded stubs are shell scripts")
	}
	for _, tc := range []struct {
		name    string
		pinErr  error
		wantURL []string
	}{
		{"pin gone", fmt.Errorf("download x: %w", errAssetGone), []string{"ffmpeg-n8.1-latest-", "ffmpeg-master-latest-"}},
		{"offline", errors.New("offline"), []string{"ffmpeg-n8.1-latest-"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			var got []string
			dl := func(_ context.Context, s spec, into string) error {
				got = append(got, s.combinedURL)
				if strings.Contains(s.combinedURL, "-n8.1-") {
					return tc.pinErr
				}
				writeStubs(t, into, "N-1-g0")
				return nil
			}
			fm, fp := ensure(context.Background(), dir, discard(), "linux", "amd64", dl, func(func()) {})
			if len(got) != len(tc.wantURL) {
				t.Fatalf("downloads %q, want %q", got, tc.wantURL)
			}
			for i, want := range tc.wantURL {
				if !strings.Contains(got[i], want) {
					t.Errorf("download %d = %q, want %q", i, got[i], want)
				}
			}
			if gotTools := fm != "" && fp != ""; gotTools != (tc.pinErr == nil || errors.Is(tc.pinErr, errAssetGone)) {
				t.Errorf("ensure = %q, %q", fm, fp)
			}
		})
	}
}

// A swap a failed rename stopped (a locked executable on Windows) keeps the
// stage, and the next start swaps in what it still holds; what a download
// stopped part way left in the tools folder is removed at the next start.
func TestPromoteStagedResumesAndStaleDownloadsGo(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("the cached stubs are shell scripts; folder permissions differ")
	}
	dir := t.TempDir()
	writeStubs(t, dir, "N-1-g0")
	next := filepath.Join(dir, stagedDir)
	if err := os.MkdirAll(next, 0o750); err != nil {
		t.Fatal(err)
	}
	writeStubs(t, next, "n8.1.3")
	stale := filepath.Join(dir, downloadPrefix+"123")
	if err := os.MkdirAll(stale, 0o750); err != nil {
		t.Fatal(err)
	}
	// A tool copy a stop cut off before its rename (writeExec).
	partial := filepath.Join(dir, partialPrefix+binName("ffmpeg")+"-456")
	if err := os.WriteFile(partial, []byte("half a binary"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The tools folder can't take the rename: nothing swapped, the stage kept.
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	promoteStaged(context.Background(), dir, discard())
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if fm, fp := Cached(next); fm == "" || fp == "" {
		t.Fatalf("stage after a failed swap = %q, %q, want it kept", fm, fp)
	}
	// Half a swap: ffprobe already moved, ffmpeg still staged.
	if err := os.Rename(filepath.Join(next, binName("ffprobe")), filepath.Join(dir, binName("ffprobe"))); err != nil {
		t.Fatal(err)
	}
	fm, fp := ensure(context.Background(), dir, discard(), "linux", "amd64",
		func(context.Context, spec, string) error { t.Error("downloaded"); return nil }, func(func()) {})
	for _, p := range []string{fm, fp} {
		if v, err := Version(context.Background(), p); err != nil || v != "n8.1.3" {
			t.Errorf("%s = %q %v, want the release build", filepath.Base(p), v, err)
		}
	}
	for _, gone := range []string{next, stale, partial} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Errorf("%s still there: %v", filepath.Base(gone), err)
		}
	}
}

// A download follows redirects only to https: a hop to plain http is refused
// and nothing is extracted, while an https hop is followed.
func TestFetchArchiveRefusesAnHTTPRedirect(t *testing.T) {
	t.Parallel()
	zipped := buildZip(t, map[string]string{binName("ffprobe"): "FFPROBE"})
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(zipped) }))
	defer plain.Close()
	hop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL+"/ffprobe.zip", http.StatusFound)
	}))
	defer hop.Close()
	dir := t.TempDir()
	if err := fetchArchive(t.Context(), hop.URL+"/ffprobe.zip", "zip", "", dir); err == nil || !strings.Contains(err.Error(), "not https") {
		t.Fatalf("a redirect to http: %v, want refused", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("a refused redirect wrote %d files", len(entries))
	}
	next, err := http.NewRequest(http.MethodGet, "https://example.com/ffprobe.zip", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := httpsRedirectsOnly(next, make([]*http.Request, 9)); err != nil {
		t.Fatalf("an https redirect: %v", err)
	}
	if err := httpsRedirectsOnly(next, make([]*http.Request, 10)); err == nil {
		t.Fatal("an eleventh redirect was followed")
	}
}
