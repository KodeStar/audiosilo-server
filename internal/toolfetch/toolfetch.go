// Package toolfetch fetches ffmpeg/ffprobe on demand when the host doesn't already
// have them, so native (non-Docker) builds stay a small download instead of
// bundling ~100 MB of media tools most machines already have.
//
// Resolution order is owned by the caller (internal/launcher): an explicit path, then
// next to the executable, then $PATH. Only when none of those turn up a tool does
// the caller fall back here, which caches a static build under <data>/tools/ and
// reuses it forever. Everything degrades gracefully: offline or an unsupported
// platform just means no ffmpeg (path-derived metadata still works, transcoding is
// off) and a retry on the next start.
//
// Integrity: downloads are HTTPS-only from pinned, reputable hosts (GitHub release
// assets from BtbN's FFmpeg-Builds for Linux/Windows; Martin Riedl's build server
// for macOS, one pinned release build per architecture whose zips are checked
// against pinned SHA-256 sums), and every downloaded binary is sanity-checked by
// running `-version` before it's adopted. BtbN's assets are rebuilt in place at
// each point release, so they carry no pin.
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
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// maxToolBytes caps a single extracted binary (defends against a decompression
// bomb and is comfortably above ffmpeg's real size).
const maxToolBytes = 300 << 20 // 300 MiB

// spec describes where this platform's tools come from. Either combinedURL (one
// archive holding bin/ffmpeg + bin/ffprobe, BtbN) or the separate per-tool zips
// (macOS) are set.
type spec struct {
	combinedURL  string
	combinedKind string // "tar.xz" | "zip"
	ffmpegURL    string // separate per-tool zips (each holds the bare binary)
	ffprobeURL   string
	// ffmpegSHA256 and ffprobeSHA256 pin the per-tool zips (hex SHA-256 of the
	// download): a zip that differs is refused before anything is extracted.
	ffmpegSHA256  string
	ffprobeSHA256 string
	// masterURL is BtbN's master build of the same platform, fetched only when
	// combinedURL is gone (errAssetGone: BtbN dropped the pinned branch) and no
	// tools are cached: working tools, with the in-process probe off.
	masterURL string
}

// errAssetGone is a download's HTTP 404: the asset is no longer published.
var errAssetGone = errors.New("asset not found")

const btbn = "https://github.com/BtbN/FFmpeg-Builds/releases/download/latest"

// btbnBranch is the FFmpeg release branch the Linux and Windows builds come
// from: BtbN's "latest" release carries an n<branch>-latest asset per platform,
// rebuilt at each point release, whose -version reads "n8.1...". Never master:
// its "N-..." version names no release, and the in-process probe follows a
// known release's rules only (metadata.rulesFor), so a master build turned it
// off on every native Linux and Windows install (server#269). Move it only to
// a branch metadata's knownRules has. CI pins a build of the same branch in
// .github/actions/setup-ffmpeg: move both together.
const btbnBranch = "8.1"

// btbnAsset is the URL of BtbN's newest btbnBranch build for platform
// ("linux64", "win64", ...), an archive of kind ext ("tar.xz" or "zip").
func btbnAsset(platform, ext string) string {
	return btbn + "/ffmpeg-n" + btbnBranch + "-latest-" + platform + "-lgpl-" + btbnBranch + "." + ext
}

// btbnSpec is the download spec of BtbN's platform build, an archive of kind
// ext: the pinned branch's, and master's should that be gone.
func btbnSpec(platform, ext string) spec {
	return spec{combinedURL: btbnAsset(platform, ext), combinedKind: ext,
		masterURL: btbn + "/ffmpeg-master-latest-" + platform + "-lgpl." + ext}
}

// specFor returns the download spec for an OS/arch, or ok=false when there's no
// known static source (the caller then just runs without ffmpeg).
func specFor(goos, goarch string) (spec, bool) {
	switch goos + "/" + goarch {
	case "linux/amd64":
		return btbnSpec("linux64", "tar.xz"), true
	case "linux/arm64":
		return btbnSpec("linuxarm64", "tar.xz"), true
	case "windows/amd64":
		return btbnSpec("win64", "zip"), true
	case "windows/arm64":
		return btbnSpec("winarm64", "zip"), true
	case "darwin/amd64":
		return macSpec("amd64/1783018342_8.1.2",
			"a52ef43883f44c219766d4b3bdde4e635b35465d0b704c01c3a0566b59775df9",
			"5408ca588c8c72b0dde3afe676d0a7acf25ef97e55ae6eba5c7bede1cda42695"), true
	case "darwin/arm64":
		return macSpec("arm64/1783011502_8.1.2",
			"ef1aa60006c7b77ce170c1608c08d8e4ba1c30c5746f2ac986ded932d0ac2c3c",
			"c39787f4af7a3932502d2d48db6f6feaaa836b48a73ef78c32cc3285df61dfaf"), true
	}
	return spec{}, false
}

// macBuilds is Martin Riedl's build server's macOS downloads (evermeet.cx, the
// source before it, answers its download API with HTTP 410 since late 2026:
// server#622).
const macBuilds = "https://ffmpeg.martin-riedl.de/download/macos/"

// macSpec is the download spec of one pinned macOS release build, build being
// "<arch>/<build id>_<version>" under macBuilds: a native build per
// architecture, of the release branch the in-process probe knows (btbnBranch's,
// so a Mac's probe is on as Linux's and Windows' are), each tool a zip holding
// the bare binary, pinned by its SHA-256. A new pin moves the build and both
// sums together (the server publishes `<zip>.sha256` beside each).
func macSpec(build, ffmpegSHA256, ffprobeSHA256 string) spec {
	return spec{
		ffmpegURL: macBuilds + build + "/ffmpeg.zip", ffmpegSHA256: ffmpegSHA256,
		ffprobeURL: macBuilds + build + "/ffprobe.zip", ffprobeSHA256: ffprobeSHA256,
	}
}

// binName is the on-disk tool filename for this OS (ffmpeg / ffmpeg.exe).
func binName(tool string) string {
	if runtime.GOOS == "windows" {
		return tool + ".exe"
	}
	return tool
}

// Cached returns the cached paths for ffmpeg and ffprobe in dir, each "" if absent
// or not runnable.
func Cached(dir string) (ffmpeg, ffprobe string) {
	return cachedOne(dir, "ffmpeg"), cachedOne(dir, "ffprobe")
}

func cachedOne(dir, tool string) string {
	p := filepath.Join(dir, binName(tool))
	if info, err := os.Stat(p); err == nil && !info.IsDir() {
		return p
	}
	return ""
}

// Ensure returns usable ffmpeg/ffprobe paths under dir, downloading a static build
// for the current platform if they aren't cached yet. Either result is "" when the
// tool couldn't be made available (offline, unsupported platform, or a failed
// integrity check) - the caller degrades gracefully and retries next start. A
// cached BtbN master build is kept for this run while the release build is
// fetched in the background for the next start (replaceMaster).
func Ensure(ctx context.Context, dir string, log *slog.Logger) (ffmpeg, ffprobe string) {
	return ensure(ctx, dir, log, runtime.GOOS, runtime.GOARCH, download, func(f func()) { go f() })
}

// ensure is Ensure for platform goos/goarch, downloading with dl; bg runs the
// background release fetch.
func ensure(ctx context.Context, dir string, log *slog.Logger, goos, goarch string, dl func(context.Context, spec, string) error, bg func(func())) (ffmpeg, ffprobe string) {
	removeStaleDownloads(dir)
	promoteStaged(ctx, dir, log)
	// Verify the cached copies rather than trusting a bare stat - a download killed
	// mid-write (before writeExec became atomic, or a disk/FS fault) can leave a
	// non-runnable binary that a stat happily reports as present. verified discards a
	// failing one so we fall through and re-download it.
	if ffmpeg, ffprobe = Cached(dir); ffmpeg != "" && ffprobe != "" {
		ffmpeg = verified(ctx, ffmpeg, log)
		ffprobe = verified(ctx, ffprobe, log)
		if ffmpeg != "" && ffprobe != "" {
			replaceMaster(ctx, dir, log, goos, goarch, dl, bg, ffprobe)
			return ffmpeg, ffprobe
		}
	}
	s, ok := specFor(goos, goarch)
	if !ok {
		log.Warn("no ffmpeg auto-download source for this platform; install ffmpeg to enable chapters/transcoding",
			"platform", goos+"/"+goarch)
		return Cached(dir)
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		log.Warn("ffmpeg auto-download: cannot create tools dir", "dir", dir, "err", err)
		return Cached(dir)
	}
	log.Info("ffmpeg/ffprobe not found locally - downloading a static build (one time)", "into", dir)
	err := dl(ctx, s, dir)
	if errors.Is(err, errAssetGone) && s.masterURL != "" {
		// BtbN no longer publishes the pinned branch: its master build works,
		// with the in-process probe off (its version names no release); a later
		// start fetches a release build in the background (replaceMaster).
		log.Warn("the pinned ffmpeg "+btbnBranch+" build is gone; downloading BtbN's master build instead", "err", err)
		err = dl(ctx, spec{combinedURL: s.masterURL, combinedKind: s.combinedKind}, dir)
	}
	if err != nil {
		log.Warn("ffmpeg auto-download failed; running without it (will retry next start)", "err", err)
		return Cached(dir)
	}
	ffmpeg, ffprobe = Cached(dir)
	// Adopt only binaries that actually run on this machine.
	ffmpeg = verified(ctx, ffmpeg, log)
	ffprobe = verified(ctx, ffprobe, log)
	if ffmpeg != "" || ffprobe != "" {
		log.Info("ffmpeg/ffprobe downloaded", "ffmpeg", ffmpeg != "", "ffprobe", ffprobe != "")
	}
	return ffmpeg, ffprobe
}

const (
	// stagedDir (under the tools dir) holds a release build fetched in the
	// background, swapped in at the next start (promoteStaged).
	stagedDir = "next"
	// failedMarker's modification time records when the last background
	// release fetch failed, so a host that can't download doesn't retry every
	// start.
	failedMarker = ".release-fetch-failed"
	// releaseRetry is how long a failed background fetch waits before the next.
	releaseRetry = 24 * time.Hour
)

// replaceMaster starts the swap of a cached BtbN master build (an older
// server's download, whose "N-..." version the in-process probe doesn't know)
// for the pinned branch's. It never blocks start-up: the cached pair serves this
// run, the release build is fetched in the background into <dir>/next and
// swapped in at the next start. A failed fetch is retried no sooner than
// releaseRetry later. Any other cached pair is left as it is.
func replaceMaster(ctx context.Context, dir string, log *slog.Logger, goos, goarch string, dl func(context.Context, spec, string) error, bg func(func()), ffprobe string) {
	s, ok := specFor(goos, goarch)
	if !ok || s.combinedURL == "" {
		return
	}
	if v, err := Version(ctx, ffprobe); err != nil || !strings.HasPrefix(v, "N-") {
		return
	}
	marker := filepath.Join(dir, failedMarker)
	if fi, err := os.Stat(marker); err == nil && time.Since(fi.ModTime()) < releaseRetry {
		log.Info("the cached ffmpeg/ffprobe is a master build; the "+btbnBranch+" release download failed recently, keeping it",
			"retry_after", fi.ModTime().Add(releaseRetry).UTC().Format(time.RFC3339))
		return
	}
	log.Info("the cached ffmpeg/ffprobe is a master build; fetching the "+btbnBranch+" release build in the background for the next start", "into", dir)
	bg(func() { fetchRelease(ctx, dir, marker, log, s, dl) })
}

// fetchRelease downloads the release build into <dir>/next and checks it. A
// failure (not a shutdown) writes the back-off marker; a success clears it.
func fetchRelease(ctx context.Context, dir, marker string, log *slog.Logger, s spec, dl func(context.Context, spec, string) error) {
	next := filepath.Join(dir, stagedDir)
	fail := func(err error) {
		_ = os.RemoveAll(next)
		if ctx.Err() != nil {
			return // shut down mid-fetch: try again next start, no back-off
		}
		log.Warn("ffmpeg release download failed; keeping the cached build", "err", err, "retry_in", releaseRetry)
		_ = os.WriteFile(marker, nil, 0o600)
		now := time.Now()
		_ = os.Chtimes(marker, now, now) // an existing marker's time, too
	}
	_ = os.RemoveAll(next)
	if err := os.MkdirAll(next, 0o750); err != nil {
		fail(err)
		return
	}
	if err := dl(ctx, s, next); err != nil {
		fail(err)
		return
	}
	if _, _, ok := verifiedPair(ctx, next, log); !ok {
		fail(fmt.Errorf("the downloaded release build failed its self-check"))
		return
	}
	_ = os.Remove(marker)
	log.Info("ffmpeg/ffprobe " + btbnBranch + " release build downloaded; it is used from the next start")
}

// promoteStaged moves a checked release build from <dir>/next into dir (the
// background fetch of an earlier run), ffprobe first (the one the in-process
// probe needs). A stage that fails its check is removed; a rename that fails (a
// locked executable on Windows) keeps what is left of the stage for the next
// start, which swaps in what it still holds.
func promoteStaged(ctx context.Context, dir string, log *slog.Logger) {
	next := filepath.Join(dir, stagedDir)
	if _, err := os.Stat(next); err != nil {
		return
	}
	// A stage holds both, checked as a pair, or one: what a swap stopped half
	// way left. None (a download stopped part way) or a check failed: removed.
	fm, fp := Cached(next)
	pair := fm != "" && fp != ""
	fm, fp = verified(ctx, fm, log), verified(ctx, fp, log)
	if fm == "" && fp == "" || pair && (fm == "" || fp == "") {
		_ = os.RemoveAll(next)
		return
	}
	for _, p := range []string{fp, fm} {
		if p == "" {
			continue
		}
		if err := os.Rename(p, filepath.Join(dir, filepath.Base(p))); err != nil {
			log.Warn("could not swap in the ffmpeg release build; trying again at the next start", "err", err)
			return
		}
	}
	_ = os.RemoveAll(next)
	log.Info("swapped in the ffmpeg/ffprobe "+btbnBranch+" release build", "dir", dir)
}

// downloadPrefix names the temporary folders a download unpacks into, inside
// the folder it fills, so one a stopped server left is found (and removed) at
// the next start rather than left in the system's temp folder.
const downloadPrefix = ".download-"

// partialPrefix names the temporary file writeExec streams a tool into beside
// its final path.
const partialPrefix = ".partial-"

// removeStaleDownloads removes what downloads into dir stopped part way left:
// their unpack folders and a tool copy cut off before its rename (writeExec).
func removeStaleDownloads(dir string) {
	for _, prefix := range []string{downloadPrefix, partialPrefix} {
		stale, _ := filepath.Glob(filepath.Join(dir, prefix+"*"))
		for _, p := range stale {
			_ = os.RemoveAll(p)
		}
	}
}

// verifiedPair returns dir's ffmpeg and ffprobe when both are there and pass
// their self-check (verified removes a failing one).
func verifiedPair(ctx context.Context, dir string, log *slog.Logger) (ffmpeg, ffprobe string, ok bool) {
	ffmpeg, ffprobe = Cached(dir)
	ffmpeg, ffprobe = verified(ctx, ffmpeg, log), verified(ctx, ffprobe, log)
	return ffmpeg, ffprobe, ffmpeg != "" && ffprobe != ""
}

// verified returns path if `<path> -version` runs, else "" (and removes the file).
func verified(ctx context.Context, path string, log *slog.Logger) string {
	if path == "" {
		return ""
	}
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := exec.CommandContext(cctx, path, "-version").Run(); err != nil {
		log.Warn("downloaded tool failed its self-check; discarding", "path", path, "err", err)
		_ = os.Remove(path)
		return ""
	}
	return path
}

// download fetches and extracts ffmpeg + ffprobe into dir per the platform spec.
func download(ctx context.Context, s spec, dir string) error {
	tmp, err := os.MkdirTemp(dir, downloadPrefix)
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	if s.combinedURL != "" {
		if err := fetchArchive(ctx, s.combinedURL, s.combinedKind, "", tmp); err != nil {
			return err
		}
	} else {
		if err := fetchArchive(ctx, s.ffmpegURL, "zip", s.ffmpegSHA256, tmp); err != nil {
			return err
		}
		if err := fetchArchive(ctx, s.ffprobeURL, "zip", s.ffprobeSHA256, tmp); err != nil {
			return err
		}
	}

	// Pull the two binaries out of whatever directory layout the archive used.
	want := map[string]bool{binName("ffmpeg"): true, binName("ffprobe"): true}
	found := 0
	err = filepath.WalkDir(tmp, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !want[d.Name()] {
			return nil
		}
		if cerr := copyExec(p, filepath.Join(dir, d.Name())); cerr != nil {
			return cerr
		}
		found++
		return nil
	})
	if err != nil {
		return err
	}
	if found == 0 {
		return fmt.Errorf("archive contained no ffmpeg/ffprobe binaries")
	}
	return nil
}

// fetchArchive downloads url and extracts it into destDir. tar.xz is handled by
// shelling out to the system tar (present on Linux/macOS); zip uses the stdlib.
// A zip whose SHA-256 isn't wantSHA256 (hex; "" checks nothing) is refused
// before anything is extracted; only the per-tool zips carry a pin.
func fetchArchive(ctx context.Context, url, kind, wantSHA256, destDir string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 5 * time.Minute, CheckRedirect: httpsRedirectsOnly}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("download %s: %w", url, errAssetGone)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: HTTP %d", url, resp.StatusCode)
	}

	switch kind {
	case "tar.xz":
		f, err := os.CreateTemp(destDir, "dl-*.tar.xz")
		if err != nil {
			return err
		}
		defer func() { _ = os.Remove(f.Name()) }()
		if _, err := io.Copy(f, resp.Body); err != nil {
			f.Close()
			return err
		}
		f.Close()
		// -J = xz; tar contains the archive's path safety.
		cmd := exec.CommandContext(ctx, "tar", "-xJf", f.Name(), "-C", destDir)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("tar extract: %v: %s", err, out)
		}
		return nil
	case "zip":
		return extractZip(resp.Body, wantSHA256, destDir)
	default:
		return fmt.Errorf("unknown archive kind %q", kind)
	}
}

// httpsRedirectsOnly is the download client's redirect policy: the default cap
// of 10, and never a hop to anything but https, so a pinned https URL can't be
// sent to plain http (a BtbN asset carries no checksum).
func httpsRedirectsOnly(req *http.Request, via []*http.Request) error {
	if req.URL.Scheme != "https" {
		return fmt.Errorf("redirect to %s refused: not https", req.URL.Redacted())
	}
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	return nil
}

// extractZip writes only the ffmpeg/ffprobe binaries from a zip stream into
// destDir (basename only - avoids zip-slip and skips the rest of the archive),
// once the whole zip's SHA-256 is wantSHA256 (hex; "" checks nothing).
func extractZip(r io.Reader, wantSHA256, destDir string) error {
	buf, err := io.ReadAll(io.LimitReader(r, maxToolBytes+1))
	if err != nil {
		return err
	}
	if int64(len(buf)) > maxToolBytes {
		return fmt.Errorf("zip exceeds %d bytes", maxToolBytes)
	}
	if wantSHA256 != "" {
		if sum := sha256.Sum256(buf); hex.EncodeToString(sum[:]) != wantSHA256 {
			return fmt.Errorf("zip checksum %x does not match the pinned %s", sum, wantSHA256)
		}
	}
	zr, err := zip.NewReader(bytes.NewReader(buf), int64(len(buf)))
	if err != nil {
		return err
	}
	want := map[string]bool{binName("ffmpeg"): true, binName("ffprobe"): true}
	for _, zf := range zr.File {
		base := filepath.Base(zf.Name)
		if zf.FileInfo().IsDir() || !want[base] {
			continue
		}
		rc, err := zf.Open()
		if err != nil {
			return err
		}
		err = writeExec(filepath.Join(destDir, base), io.LimitReader(rc, maxToolBytes))
		rc.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// copyExec copies src to dst as an executable.
func copyExec(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	return writeExec(dst, io.LimitReader(in, maxToolBytes))
}

// writeExec writes r to path (0o755) atomically: it streams into a sibling temp
// file and renames it into place only after a clean close, so a process killed
// mid-copy can never leave a truncated binary at the final path (which Ensure
// would then adopt forever, since a stat can't tell a partial file from a whole
// one).
func writeExec(path string, r io.Reader) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), partialPrefix+filepath.Base(path)+"-")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }() // no-op once renamed into place
	if _, err := io.Copy(tmp, r); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0o755); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// Dir is where Ensure keeps downloaded tools for a data directory.
func Dir(dataDir string) string { return filepath.Join(dataDir, "tools") }

// Version runs `<path> -version` and returns the version it names: the word
// after "version" on its first line ("6.1.1-3ubuntu5" from "ffmpeg version
// 6.1.1-3ubuntu5 Copyright ..."), or "" if the line doesn't say.
func Version(ctx context.Context, path string) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, path, "-version").Output()
	if err != nil {
		return "", err
	}
	return parseVersion(string(out)), nil
}

func parseVersion(out string) string {
	line, _, _ := strings.Cut(out, "\n")
	f := strings.Fields(line)
	for i := 0; i+1 < len(f); i++ {
		if f[i] == "version" {
			return f[i+1]
		}
	}
	return ""
}
