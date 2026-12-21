package metadata

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/dhowden/tag"
)

func fixture(name string) string { return filepath.Join(probeFixtures, name) }

// An ffprobe's -version names the rules the probe follows: a release it knows
// by major.minor, whatever the patch or the distribution's suffix; anything
// else (an older or newer release, a master build, not ffprobe) none.
func TestRulesFor(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		version string
		want    ffRules
	}{
		{"ffprobe version 7.1.1 Copyright (c) 2007-2025 the FFmpeg developers\nbuilt with", ff7},
		{"ffprobe version 7.1.1-3ubuntu1 Copyright (c) 2007-2025", ff7},
		{"ffprobe version 7.1 Copyright", ff7},
		{"ffprobe version 8.1.3 Copyright (c) 2007-2026 the FFmpeg developers", ff8},
		{"ffprobe version n8.1.3-12-gdeadbeef Copyright", ff8},
		{"ffprobe version n8.1.3-25-g611cec792a-20261029 Copyright (c) 2007-2026 the FFmpeg developers", ff8}, // BtbN's n8.1-latest (toolfetch)
		{"ffprobe version n8.1-7-g1a2b3c4d5e-20261028 Copyright (c) 2007-2026", ff8},
		{"ffprobe version 8.1-static https://johnvansickle.com", ff8},
		{"ffprobe version 9.1 Copyright (c) 2007-2026 the FFmpeg developers", ff9}, // Alpine 3.25, Homebrew
		{"ffprobe version n9.1.2-3-gdeadbeef Copyright", ff9},
		{"ffprobe version 8.0 Copyright", ffNone},
		{"ffprobe version 7.0.2 Copyright", ffNone},
		{"ffprobe version 6.1.1-3ubuntu5 Copyright", ffNone},
		{"ffprobe version 9.0 Copyright", ffNone},
		{"ffprobe version N-121510-g6e6a2b6f2c-20251028 Copyright", ffNone},
		{"ffmpeg version 8.1.3 Copyright", ffNone},
		{`{"format":{}}`, ffNone},
		{"", ffNone},
	} {
		if got := rulesFor(tc.version); got != tc.want {
			t.Errorf("rulesFor(%q) = %d, want %d", tc.version, got, tc.want)
		}
	}
}

// fakeFFprobe is an ffprobe stand-in naming version as its release, which
// appends each file it is asked to read to a log and answers a duration of 1 s
// and no chapters (exits 1 with ffmpeg's rejection when reject).
func fakeFFprobe(t *testing.T, version string, reject bool) (probe, log string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the ffprobe stand-in is a shell script")
	}
	dir := t.TempDir()
	probe, log = filepath.Join(dir, "ffprobe"), filepath.Join(dir, "log")
	answer := `echo '{"streams":[{"codec_name":"fake","codec_type":"audio"}],"format":{"duration":"1.000000"}}'`
	if reject {
		answer = `echo "[mov,mp4 @ 0x1] moov atom not found" >&2; echo "$f: Invalid data found when processing input" >&2; exit 1`
	}
	script := `#!/bin/sh
if [ "$1" = "-version" ]; then echo "ffprobe version ` + version + ` Copyright (c) 2007-2026"; exit 0; fi
for f; do :; done; f=${AUDIOSILO_TEST_INPUT:-$f}
echo "$f" >> '` + log + `'
` + answer + "\n"
	// Held so no exec another parallel test forks meanwhile inherits the file
	// still open for writing; running it would otherwise fail with ETXTBSY
	// ("text file busy", golang/go#22315) on Linux.
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	if err := os.WriteFile(probe, []byte(script), 0o755); err != nil { //nolint:gosec // G306: the stand-in must be executable
		t.Fatal(err)
	}
	return probe, log
}

// runs is how many files the stand-in was asked to read.
func runs(t *testing.T, log string) int {
	t.Helper()
	data, err := os.ReadFile(log)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(data), "\n")
}

// With an ffprobe of a release it knows, Extract answers in-process (the
// fixture's own duration and chapters, the stand-in never run); for a file it
// is unsure of, ffprobe reads it and a failure is ffprobe's own error, as the
// Health page shows it.
func TestExtractProbesInProcess(t *testing.T) {
	t.Parallel()
	probe, log := fakeFFprobe(t, "8.1.3", true)
	md, err := Extract(fixture("m4b-aac-chap.m4b"), probe)
	if err != nil || md.ProbeErr != nil {
		t.Fatalf("Extract: %v, %v", err, md.ProbeErr)
	}
	if md.Duration != 5.3 || len(md.Chapters) != 3 || md.Codec != "aac" || md.Chapters[1].Title != "Middle part é" {
		t.Errorf("duration %v, codec %q, chapters %+v; want the fixture's 5.3 s, aac, three chapters", md.Duration, md.Codec, md.Chapters)
	}
	if md.Title != "The Spike Book (Unabridged)" || md.Narrator != "Nick Narrator" {
		t.Errorf("title %q narrator %q", md.Title, md.Narrator)
	}
	if n := runs(t, log); n != 0 {
		t.Errorf("ffprobe read %d files, want none", n)
	}
	md, _ = Extract(fixture("craft-m4b-truncated.m4b"), probe)
	if !errors.Is(md.ProbeErr, ErrProbeRejected) || !strings.Contains(md.ProbeErr.Error(), "moov atom not found") {
		t.Errorf("a file neither reads: ProbeErr %v, want ffprobe's rejection", md.ProbeErr)
	}
	if n := runs(t, log); n != 1 {
		t.Errorf("ffprobe read %d files, want the one the probe left to it", n)
	}
}

// An ffprobe whose release the probe knows no rules for reads every file, as
// before the probe; so does one ForceFFprobeForTests names, whose -version is
// never asked.
func TestExtractLeavesUnknownReleasesToFFprobe(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, version string
		force         bool
	}{
		{"older release", "6.1.1-3ubuntu5", false},
		{"master build", "N-121510-g6e6a2b6f2c-20251028", false},
		{"forced", "8.1.3", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			probe, log := fakeFFprobe(t, tc.version, false)
			if tc.force {
				ForceFFprobeForTests(probe)
			}
			md, _ := Extract(fixture("mp3-v23-chap.mp3"), probe)
			if md.Duration != 1 || md.Codec != "fake" || len(md.Chapters) != 0 {
				t.Errorf("duration %v codec %q chapters %d, probe error %v: want ffprobe's answer", md.Duration, md.Codec, len(md.Chapters), md.ProbeErr)
			}
			if n := runs(t, log); n != 1 {
				t.Errorf("ffprobe read %d files, want 1", n)
			}
		})
	}
}

// With no ffprobe ("") the in-process probe still answers, by FFmpeg 8.1's
// rules (SCAN-SPIKE decision 2, server#269); a file it is unsure of has no
// duration and no ProbeErr, as every file had before; ExtractTags reads the
// tags alone.
func TestExtractWithoutFFprobe(t *testing.T) {
	t.Parallel()
	md, err := Extract(fixture("m4b-aac-chap.m4b"), "")
	if err != nil || md.ProbeErr != nil {
		t.Fatal(err, md.ProbeErr)
	}
	if md.Duration != 5.3 || len(md.Chapters) != 3 || md.Codec != "aac" {
		t.Errorf("duration %v codec %q chapters %d, want the probe's answer", md.Duration, md.Codec, len(md.Chapters))
	}
	if md.Title != "The Spike Book (Unabridged)" {
		t.Errorf("title %q, want the tags' title", md.Title)
	}
	// A VBR MP3 with no Xing/VBRI header: its frames counted, with no ffprobe
	// too (SRV-16).
	counted, err := Extract(fixture("craft-junk-vbr.mp3"), "")
	if err != nil || counted.ProbeErr != nil || ffTime(counted.Duration) != countedFixtures["craft-junk-vbr.mp3"] || counted.Codec != "mp3" {
		t.Errorf("header-less VBR MP3: %v, duration %v codec %q, want its frames counted", err, counted.Duration, counted.Codec)
	}
	// A concatenated MP3: ffprobe's reading, which nothing gives here.
	unsure, err := Extract(fixture("craft-concat.mp3"), "")
	if err != nil || unsure.ProbeErr != nil || unsure.ProbeTimedOut() {
		t.Fatal(err, unsure.ProbeErr, unsure.ProbeTimedOut())
	}
	if unsure.Duration != 0 || unsure.Codec != "" {
		t.Errorf("unsure file: duration %v codec %q, want none", unsure.Duration, unsure.Codec)
	}
	tags := ExtractTags(t.Context(), filepath.Dir(fixture("m4b-aac-chap.m4b")), fixture("m4b-aac-chap.m4b"), ProbeTimeout)
	if tags.OpenErr != nil || tags.Title != "The Spike Book (Unabridged)" || tags.Duration != 0 || tags.Codec != "" || len(tags.Chapters) != 0 {
		t.Errorf("ExtractTags: %+v, want the tags alone", tags)
	}
	if ExtractTags(t.Context(), filepath.Dir(filepath.Join(t.TempDir(), "gone.mp3")), filepath.Join(t.TempDir(), "gone.mp3"), ProbeTimeout).OpenErr == nil {
		t.Error("ExtractTags of a missing file: no OpenErr")
	}
}

// slowFile is a file whose reads never return while hang is open (a share
// that stopped answering).
type slowFile struct {
	r    io.ReaderAt
	hang chan struct{}
}

func (f slowFile) ReadAt(p []byte, off int64) (int, error) {
	<-f.hang
	return f.r.ReadAt(p, off)
}

// A read from the file that never returns is given up at the deadline: the
// bounded read ends with the deadline's reason, never a hang (server#269 item
// 4), and the caller's buffer is never written after it gives up.
func TestBoundedReadGivesUpOnAHungRead(t *testing.T) {
	t.Parallel()
	hang := make(chan struct{})
	t.Cleanup(func() { close(hang) })
	b := newBlockFile(slowFile{r: bytes.NewReader(make([]byte, 1<<20)), hang: hang}, 1<<20)
	ctx, cancel := context.WithTimeoutCause(context.Background(), 50*time.Millisecond, errReadDeadline)
	defer cancel()
	start := time.Now()
	why := b.bounded(ctx, func() { b.bytesAt(0, 16) })
	if why != "limit: read deadline" || !timedOutReason(why) {
		t.Errorf("why %q, want the read deadline", why)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("gave up after %v", took)
	}
	// Disarmed again: a later read goes straight to the file.
	if b.ctx != nil {
		t.Error("still armed")
	}
}

// With no ffprobe, a read that ran out of time says so (ProbeTimedOut), so a
// scan can read it again alone; one out of bytes or unsure doesn't.
func TestTimedOutReason(t *testing.T) {
	t.Parallel()
	for reason, want := range map[string]bool{
		"limit: probe deadline":                 true,
		"tags: limit: read deadline":            true,
		"limit: probe read budget":              false,
		"limit: context canceled":               false,
		"mp3: no Xing/VBRI frame count and not": false,
		"":                                      false,
	} {
		if got := timedOutReason(reason); got != want {
			t.Errorf("timedOutReason(%q) = %t, want %t", reason, got, want)
		}
	}
}

// The tag read runs under the read's deadline too: a file whose reads don't
// answer in time gives no tags (readFile then runs no probe), and, with no
// ffprobe to ask, a ProbeTimedOut reading (server#269 items 4 and 6). The read
// hangs until the test ends, so only the deadline can end it, however slowly
// the machine runs: a read that is merely slow can land first on a busy one
// (server#308).
func TestTagReadIsBounded(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile(fixture("mp3-v23-chap.mp3"))
	if err != nil {
		t.Fatal(err)
	}
	hang := make(chan struct{})
	t.Cleanup(func() { close(hang) })
	b := newBlockFile(slowFile{r: bytes.NewReader(src), hang: hang}, int64(len(src)))
	rctx, cancel := context.WithTimeoutCause(context.Background(), 40*time.Millisecond, errReadDeadline)
	defer cancel()
	var md tag.Metadata
	why := b.bounded(rctx, func() { md, _ = tag.ReadFrom(&blockReader{b: b}) })
	if !timedOutReason(why) || md != nil {
		t.Errorf("why %q, tags %v: want the deadline and none", why, md)
	}
	m := &Metadata{timedOut: timedOutReason("tags: " + why)}
	if !m.ProbeTimedOut() || (*Metadata)(nil).ProbeTimedOut() {
		t.Error("ProbeTimedOut")
	}
}

// A tag read cut short says so (TagsUnread), so a scan's backfill records no
// empty date, genres or names for it; a whole read doesn't.
func TestTagsUnreadWhenCutShort(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	m := &Metadata{Format: "mp3"}
	if _, _, err := readFile(ctx, m, filepath.Dir(fixture("mp3-v23-chap.mp3")), fixture("mp3-v23-chap.mp3"), noFFprobeRules, false, ProbeTimeout); err != nil {
		t.Fatal(err)
	}
	if !m.TagsUnread() || m.Title != "" {
		t.Errorf("cut short: TagsUnread %t, title %q; want true and none", m.TagsUnread(), m.Title)
	}
	whole := ExtractTags(t.Context(), filepath.Dir(fixture("mp3-v23-chap.mp3")), fixture("mp3-v23-chap.mp3"), ProbeTimeout)
	if whole.TagsUnread() || whole.Title == "" || (*Metadata)(nil).TagsUnread() {
		t.Errorf("a whole read (title %q), or none, reported its tags unread", whole.Title)
	}
}

// A file that reads short of the size its stat gave (it shrank, or a read
// failed) is left to ffprobe, never answered from what was read.
func TestFastProbeReadFailureIsUnsure(t *testing.T) {
	t.Parallel()
	f, err := os.Open(fixture("mp3-cbr-bare.mp3"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	info, _ := f.Stat()
	b := newBlockFile(f, info.Size())
	b.ff = ff7
	if _, reason, _ := fastProbe(context.Background(), b, "mp3", maxProbeTime); reason != "" {
		t.Fatalf("the whole file: %s", reason)
	}
	b = newBlockFile(f, info.Size()*2)
	b.ff = ff7
	if p, reason, _ := fastProbe(context.Background(), b, "mp3", maxProbeTime); p != nil || !strings.HasPrefix(reason, "read: ") {
		t.Errorf("a file shorter than its size: %+v, %q, want a read failure", p, reason)
	}
}

// The FFmpeg rules the probe reproduces, each on the fixture made for it.
func TestFastProbeRules(t *testing.T) {
	t.Parallel()
	view := func(t *testing.T, name string, ff ffRules) *ProbeView {
		t.Helper()
		v, reason, err := probeView(fixture(name), ff)
		if err != nil || reason != "" {
			t.Fatalf("%s: %v %s", name, err, reason)
		}
		return v
	}
	titles := func(v *ProbeView) []string {
		var out []string
		for _, c := range v.Chapters {
			out = append(out, c.Title)
		}
		return out
	}
	t.Run("MP4 duration is the shortest of mdhd, the samples and the edit list", func(t *testing.T) {
		t.Parallel()
		if d := view(t, "m4b-aac-chap.m4b", ff7).Duration; d != "5.300000" {
			t.Errorf("edit list: %s", d) // the edit list leaves out the encoder's priming
		}
		if d := view(t, "craft-m4b-noelst.m4b", ff7).Duration; d != "5.323220" {
			t.Errorf("no edit list: %s", d)
		}
		if d := view(t, "craft-m4b-mdhd-short.m4b", ff7).Duration; d != "3.323220" {
			t.Errorf("mdhd shorter than the samples: %s", d)
		}
	})
	t.Run("an M4B's chapter track overrides its Nero chpl", func(t *testing.T) {
		t.Parallel()
		if got := titles(view(t, "craft-m4b-chpl-differs.m4b", ff7)); strings.Join(got, "|") != "Opening|Middle part é|The End" {
			t.Errorf("titles %q, want the chapter track's", got)
		}
		if got := titles(view(t, "craft-m4b-chplonly.m4b", ff7)); len(got) != 3 {
			t.Errorf("chpl alone: %q", got)
		}
		if got := titles(view(t, "craft-m4b-chpl-more.m4b", ff7)); len(got) != 4 || got[3] != "c-four" {
			t.Errorf("a chpl with one more: %q, want the track's three and chpl's fourth", got)
		}
	})
	t.Run("ID3: the first frame and the first tag win, TYER+TDAT merge", func(t *testing.T) {
		t.Parallel()
		v := view(t, "craft-id3v23-full.mp3", ff7)
		if v.Tags["title"] != "Kapitel 1 – Anfang" || v.Tags["date"] != "2004-05-12" || v.Tags["genre"] != "Speech" || v.Tags["narrator"] != "Ned Reader" {
			t.Errorf("tags %v", v.Tags)
		}
		v = view(t, "craft-two-id3.mp3", ff7)
		if v.Tags["album"] != "First Tag Album" || v.Tags["artist"] != "Second Tag Artist" {
			t.Errorf("two tags: %v", v.Tags)
		}
		if v := view(t, "craft-v1-and-v2.mp3", ff7); v.Tags["artist"] != "" || v.Tags["title"] != "V2 Title" {
			t.Errorf("ID3v1 read beside an ID3v2: %v", v.Tags)
		}
		if got := titles(view(t, "craft-chap-unordered.mp3", ff7)); strings.Join(got, "|") != "Third ✓|First|c1" {
			t.Errorf("CHAP frames: %q, want file order, the element id for no title", got)
		}
	})
	t.Run("FFmpeg 8.1: gapless MP3 durations, empty UTF-16 strings", func(t *testing.T) {
		t.Parallel()
		if d7, d8 := view(t, "lame-vbr.mp3", ff7).Duration, view(t, "lame-vbr.mp3", ff8).Duration; d7 == d8 || d8 != "5.300000" {
			t.Errorf("7.1 %s, 8.1 %s: want 8.1 without the encoder delay and padding", d7, d8)
		}
		v7, v8 := view(t, "craft-id3-empty-utf16.mp3", ff7), view(t, "craft-id3-empty-utf16.mp3", ff8)
		if v7.Tags["title"] != "V1 Behind Empty" {
			t.Errorf("7.1 drops the frames and reads ID3v1: %v", v7.Tags)
		}
		if s, ok := v8.Tags["series"]; !ok || s != "" || v8.Tags["title"] != "" {
			t.Errorf("8.1 reads the frames as empty strings, so no ID3v1: %v", v8.Tags)
		}
	})
	t.Run("Ogg Vorbis: the start heuristic, no format tags", func(t *testing.T) {
		t.Parallel()
		if v := view(t, "vorbis-chap.ogg", ff7); v.Duration != "5.300000" || v.Tags != nil {
			t.Errorf("%+v", v)
		}
	})
	t.Run("FLAC: repeated comments join, a chapter with no name", func(t *testing.T) {
		t.Parallel()
		v := view(t, "craft-flac-chapters.flac", ff7)
		if v.Tags["artist"] != "Plain Artist;Second Artist" || strings.Join(titles(v), "|") != "Intro|Middle|" {
			t.Errorf("%+v", v)
		}
	})
	t.Run("Matroska: TagDefault 0 keeps a language tag off the plain key", func(t *testing.T) {
		t.Parallel()
		v := view(t, "craft-mka-a.mka", ff7)
		if v.Tags["title"] != "Info Title" || v.Tags["narrator"] != "" || v.Tags["series"] != "Craft Series" {
			t.Errorf("tags %v", v.Tags)
		}
		if got := titles(v); strings.Join(got, "|") != "One|Two (no end)|Four last wins" {
			t.Errorf("chapters %q", got)
		}
		if got := titles(view(t, "craft-mka-seekhead.mka", ff7)); len(got) != 2 {
			t.Errorf("chapters after the cluster, through the SeekHead: %q", got)
		}
	})
}

// FFmpeg's dictionary: keys match without ASCII case, a replaced entry's slot
// is taken by the last entry and the new value appended, DONT_OVERWRITE keeps
// the first.
func TestAVDict(t *testing.T) {
	t.Parallel()
	var d avDict
	d.set("a", "1", 0)
	d.set("b", "2", 0)
	d.set("c", "3", 0)
	d.set("A", "4", 0)
	d.set("B", "x", dictDontOverwrite)
	var got []string
	for _, e := range d.e {
		got = append(got, e.k+"="+e.v)
	}
	if strings.Join(got, ",") != "c=3,b=2,A=4" {
		t.Errorf("entries %v", got)
	}
	d.del("C") // the last entry, A, takes c's slot: its index moves with it
	for k, want := range map[string]string{"a": "4", "B": "2"} {
		if v, ok := d.get(k); !ok || v != want {
			t.Errorf("get(%q) = %q %v, want %q", k, v, ok, want)
		}
	}
	if _, ok := d.get("c"); ok || len(d.e) != 2 {
		t.Errorf("c deleted: %v", d.e)
	}
}

// ffprobe's string validation: one U+FFFD for each sequence av_utf8_decode
// rejects. An overlong form, a surrogate, a non-character or a code past
// U+10FFFF takes its whole sequence; a bad or missing continuation byte only
// the lead byte.
func TestValidUTF8(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"plain é ✓": "plain é ✓",
		"A\xc0\xafB\xed\xa0\x80C\xef\xbf\xbeD\xf8\x88\x80\x80\x80E\xe9F": "A\uFFFDB\uFFFDC\uFFFDD\uFFFDE\uFFFDF",
		"x\xe9":    "x\uFFFD",
		"\xff\xbf": "\uFFFD\uFFFD",
		"a\uFFFFb": "a\uFFFDb",
	} {
		if got := validUTF8(in); got != want {
			t.Errorf("validUTF8(%q) = %q, want %q", in, got, want)
		}
	}
}

// avpriv_new_chapter drops a chapter that ends before it starts, and
// compute_chapters_end ends an open chapter at the next one in start order
// only: one sharing its start leaves it to the format's end.
func TestChapterListRules(t *testing.T) {
	t.Parallel()
	var l chapterList
	l.add(0, 1, 1000, 0, 0, false, "a")
	l.add(1, 1, 1000, 0, 0, false, "b")
	l.add(2, 1, 1000, 2000, 0, false, "c")
	if c := l.add(3, 1, 1000, 3000, 1000, true, "backwards"); c != nil {
		t.Errorf("a chapter ending before its start was added: %+v", c)
	}
	var got []string
	for _, c := range l.finish(5000000, 0, false) {
		got = append(got, fmt.Sprintf("%s %g-%g", c.Title, c.Start, c.End))
	}
	if strings.Join(got, "|") != "a 0-5|b 0-2|c 2-5" {
		t.Errorf("chapters %q", got)
	}
}

// zlib's uncompress: the whole stream with its checksum, in no more than the
// declared size; anything else and FFmpeg skips the frame.
func TestUncompress(t *testing.T) {
	t.Parallel()
	var z bytes.Buffer
	w := zlib.NewWriter(&z)
	_, _ = w.Write([]byte("hello world"))
	_ = w.Close()
	zb := z.Bytes()
	if u, ok := uncompress(zb, 11); !ok || string(u) != "hello world" {
		t.Errorf("exact size: %q %v", u, ok)
	}
	if u, ok := uncompress(zb, 100); !ok || string(u) != "hello world" {
		t.Errorf("declared larger: %q %v", u, ok)
	}
	if u, ok := uncompress(zb, 10); ok {
		t.Errorf("declared smaller: %q, want a failure", u)
	}
	if u, ok := uncompress(zb[:len(zb)-4], 11); ok {
		t.Errorf("no checksum: %q, want a failure", u)
	}
}

// read_ttag's genre test is sscanf's %d into an unsigned int: strtol's value
// (clamped when out of range) cut to 32 bits, then at most 191.
func TestID3Genre(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]int{"12": 12, " 12": 12, "(13": 13, "(13)Pop": 13, "4294967297": 1, "(4294967298)": 2, "-99999999999999999999": 0} {
		if g, ok := id3Genre(in); !ok || g != want {
			t.Errorf("id3Genre(%q) = %d %v, want %d", in, g, ok, want)
		}
	}
	for _, in := range []string{"192", "(-1)", "-1", "99999999999999999999", "Pop", ""} {
		if g, ok := id3Genre(in); ok {
			t.Errorf("id3Genre(%q) = %d, want no genre", in, g)
		}
	}
}

// A chapter track's tables are read only as far as they go and only in the
// shape FFmpeg reads without repairing: anything else, or too many samples,
// leaves the file to ffprobe rather than walking billions of chunks or samples.
func TestMP4ChapterTrackBounds(t *testing.T) {
	t.Parallel()
	words := func(w ...uint32) []byte {
		b := make([]byte, 4*len(w))
		for i, x := range w {
			binary.BigEndian.PutUint32(b[4*i:], x)
		}
		return b
	}
	for name, tc := range map[string]struct {
		stsz, stsc, stco []byte
		want             string
	}{
		"a chunk count past stco":    {words(0, 16, 1), words(0, 1, 1, 1, 1), words(0, 0xffffffff, 100), "mp4: chapter track tables"},
		"an stsc count past stsc":    {words(0, 16, 1), words(0, 0xffffffff, 1, 1, 1), words(0, 1, 100), "mp4: chapter track tables"},
		"an stsc not from chunk 1":   {words(0, 16, 1), words(0, 1, 0x7fffffff, 1, 1), words(0, 1, 100), "mp4: chapter track stsc"},
		"an stsc entry of 0 samples": {words(0, 16, 1), words(0, 1, 1, 0, 1), words(0, 1, 100), "mp4: chapter track stsc"},
		"billions of fixed samples":  {words(0, 16, 0x7fffffff), words(0, 1, 1, 0x7fffffff, 1), words(0, 1, 100), "mp4: chapter track with too many samples"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var file []byte
			leaf := func(b []byte) mp4Leaf {
				l := mp4Leaf{int64(len(file)), int64(len(b))}
				file = append(file, b...)
				return l
			}
			tr := &mp4Track{timescale: 1000, stts: [][2]uint32{{1, 1000}}}
			tr.stsz, tr.stsc, tr.stco = leaf(tc.stsz), leaf(tc.stsc), leaf(tc.stco)
			p := filepath.Join(t.TempDir(), "tables")
			if err := os.WriteFile(p, file, 0o600); err != nil {
				t.Fatal(err)
			}
			f, err := os.Open(p)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			s := &mp4State{b: newBlockFile(f, int64(len(file)))}
			if err := s.readChapterTrack(tr); err == nil || err.Error() != tc.want {
				t.Errorf("%v, want %s", err, tc.want)
			}
		})
	}
}

// av_rescale_rnd's AV_ROUND_NEAR_INF: halves away from zero.
func TestRescale(t *testing.T) {
	t.Parallel()
	for _, tc := range [][4]int64{{3, 1, 2, 2}, {-3, 1, 2, -2}, {5, 2, 4, 3}, {1, 1, 3, 0}, {7, 0, 3, 0}, {1, 1, 0, 0}} {
		if got := rescale(tc[0], tc[1], tc[2]); got != tc[3] {
			t.Errorf("rescale(%d, %d, %d) = %d, want %d", tc[0], tc[1], tc[2], got, tc[3])
		}
	}
}

// A rescale whose answer doesn't fit in int64 (a crafted file's: FFmpeg gives
// INT64_MIN, or wraps) leaves the file to ffprobe (server#269 item 7).
func TestRescaleOverflowIsUnsure(t *testing.T) {
	t.Parallel()
	b := newBlockFile(bytes.NewReader(nil), 0)
	why := b.bounded(context.Background(), func() { rescale(math.MaxInt64, 1_000_000, 3) })
	if why != "a time past int64" {
		t.Errorf("why %q, want the overflow", why)
	}
	if got := rescale(math.MaxInt64/2, 2, 2); got != math.MaxInt64/2 {
		t.Errorf("rescale in range = %d", got)
	}
}

// patched writes fixture name with every from (the first n of them, n > 0)
// replaced by to, into a temp file of the same extension.
func patched(t *testing.T, name string, from, to []byte, n int) string {
	t.Helper()
	src, err := os.ReadFile(fixture(name))
	if err != nil {
		t.Fatal(err)
	}
	out := bytes.Replace(src, from, to, n)
	if bytes.Equal(out, src) {
		t.Fatalf("%s holds no %q", name, from)
	}
	p := filepath.Join(t.TempDir(), "patched"+filepath.Ext(name))
	if err := os.WriteFile(p, out, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// Crafted-file edges FFmpeg reads in ways the probe doesn't model leave the
// file to ffprobe (server#269 item 7): an mvhd or mdhd timescale past
// INT32_MAX (FFmpeg's int wraps negative), an ID3v2.2 "CHA" frame (FFmpeg
// matches v2.2 frames by three letters, so it reads as a CHAP chapter).
func TestCraftedEdgesAreUnsure(t *testing.T) {
	t.Parallel()
	timescale := func(box string) string {
		src, err := os.ReadFile(fixture("m4b-aac-bare.m4b"))
		if err != nil {
			t.Fatal(err)
		}
		i := bytes.Index(src, []byte(box))
		if i < 0 || src[i+4] != 0 {
			t.Fatalf("no version 0 %s", box)
		}
		binary.BigEndian.PutUint32(src[i+4+12:], 0x80000000) // version/flags, created, modified, then the timescale
		p := filepath.Join(t.TempDir(), box+".m4b")
		if err := os.WriteFile(p, src, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for path, want := range map[string]string{
		timescale("mvhd"): "mp4: mvhd timescale past INT32_MAX",
		timescale("mdhd"): "mp4: mdhd timescale past INT32_MAX",
		patched(t, "craft-id3v22.mp3", []byte("TT2"), []byte("CHA"), 1): "mp3: ID3v2.2 CHA frame",
	} {
		for _, ff := range []ffRules{ff7, ff8} {
			if v, reason, err := probeView(path, ff); err != nil || v != nil || reason != want {
				t.Errorf("%s: %v %v %q, want %q", filepath.Base(path), v, err, reason, want)
			}
		}
	}
}

// freeBoxes is an MP4 of nothing but free boxes of every bytes, size long:
// each box header the walk reads costs it a block, so a big one reads past the
// probe's budget without ever finding a moov. delay slows every read.
type freeBoxes struct {
	every, size int64
	delay       time.Duration
}

// freeHeader is a free box's header, size long.
func freeHeader(size int64) []byte {
	h := make([]byte, 8)
	binary.BigEndian.PutUint32(h[:4], uint32(size))
	copy(h[4:], "free")
	return h
}

func (r freeBoxes) ReadAt(p []byte, off int64) (int, error) {
	time.Sleep(r.delay)
	clear(p)
	h := freeHeader(r.every)
	for box := off / r.every * r.every; box < off+int64(len(p)); box += r.every {
		for i := range h {
			if at := box + int64(i) - off; at >= 0 && at < int64(len(p)) {
				p[at] = h[i]
			}
		}
	}
	return len(p), nil
}

// The in-process probe is bounded: a file that would read past its byte
// budget, a reader too slow for its deadline, or the caller's ended context
// stops it with a limit reason (Extract then asks ffprobe), never a hang.
func TestFastProbeLimits(t *testing.T) {
	t.Parallel()
	const gib = 1 << 30
	probeWith := func(ctx context.Context, r freeBoxes, timeout time.Duration) (*probeResult, string) {
		b := newBlockFile(r, r.size)
		b.ff = ff8
		p, reason, _ := fastProbe(ctx, b, "m4b", timeout)
		return p, reason
	}
	// 2 GiB of 128 KiB boxes is 16384 headers, one 64 KiB block each: 1 GiB.
	if p, reason := probeWith(context.Background(), freeBoxes{every: 128 << 10, size: 2 * gib}, time.Minute); p != nil || reason != "limit: probe read budget" {
		t.Errorf("past the budget: %+v, %q", p, reason)
	}
	// The same shape well inside it is simply unsure (no moov).
	if p, reason := probeWith(context.Background(), freeBoxes{every: 128 << 10, size: 16 << 20}, time.Minute); p != nil || reason != "mp4: no moov" {
		t.Errorf("inside the budget: %+v, %q", p, reason)
	}
	// 10 ms a read and 1 MiB boxes: the 100 ms deadline trips after ~10 reads.
	start := time.Now()
	if p, reason := probeWith(context.Background(), freeBoxes{every: 1 << 20, size: 2 * gib, delay: 10 * time.Millisecond}, 100*time.Millisecond); p != nil || reason != "limit: probe deadline" {
		t.Errorf("a slow reader: %+v, %q", p, reason)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("a slow reader took %v to give up", took)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if p, reason := probeWith(ctx, freeBoxes{every: 1 << 20, size: gib}, time.Minute); p != nil || reason != "limit: context canceled" {
		t.Errorf("an ended context: %+v, %q", p, reason)
	}
}

// A loop that goes round without reading checks the deadline too, every 256
// ticks; disarmed (outside fastProbe) a tick never trips.
func TestBlockFileTick(t *testing.T) {
	t.Parallel()
	b := newBlockFile(bytes.NewReader(nil), 0)
	for range 1000 {
		b.tick()
	}
	ctx, cancel := context.WithTimeoutCause(context.Background(), -time.Second, errProbeDeadline)
	defer cancel()
	b.arm(ctx, maxProbeBytes)
	defer func() {
		if r := recover(); r != probeLimit("limit: probe deadline") {
			t.Errorf("recovered %v, want the deadline", r)
		}
	}()
	for range 256 {
		b.tick()
	}
	t.Error("256 ticks past the deadline never tripped it")
}

// A file past the probe's budget is read by ffprobe instead, with no error of
// its own: the limit is the probe's, not the file's.
func TestExtractFallsBackPastTheProbeBudget(t *testing.T) {
	t.Parallel()
	probe, log := fakeFFprobe(t, "8.1.3", false)
	path := filepath.Join(t.TempDir(), "huge.m4b")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	// A sparse 256 MiB of 128 KiB free boxes: 2048 headers, 128 MiB of blocks.
	const every, size = 128 << 10, 256 << 20
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	h := freeHeader(every)
	for at := int64(0); at < size; at += every {
		if _, err := f.WriteAt(h, at); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	md, err := Extract(path, probe)
	if err != nil || md.ProbeErr != nil {
		t.Fatalf("Extract: %v, %v", err, md.ProbeErr)
	}
	if md.Duration != 1 || md.Codec != "fake" {
		t.Errorf("duration %v codec %q, want ffprobe's answer", md.Duration, md.Codec)
	}
	if n := runs(t, log); n != 1 {
		t.Errorf("ffprobe read %d files, want the one past the budget", n)
	}
}

// failReader fails its test when read.
type failReader struct{ t *testing.T }

func (r failReader) ReadAt([]byte, int64) (int, error) {
	r.t.Error("read past the budget")
	return 0, io.EOF
}

// A read the budget can't cover is refused before its buffer is made (an MKV's
// EBML header can name a size up to the file's).
func TestBlockFileBudgetBeforeAllocation(t *testing.T) {
	t.Parallel()
	b := newBlockFile(failReader{t}, 1<<40)
	b.arm(context.Background(), maxProbeBytes)
	defer func() {
		if r := recover(); r != probeLimit("limit: probe read budget") {
			t.Errorf("recovered %v, want the budget", r)
		}
	}()
	b.bytesAt(0, 1<<39)
	t.Error("a read past the budget was made")
}

// TestAbandonedReadsAreCapped (server#269, server#360): a read waitRead gave
// up on holds its goroutine and its file until it returns, so with
// maxAbandonedReads of them outstanding on one mount a new read from a file
// there fails fast, the file not opened and no ffprobe run, its tags unread,
// logged once; a file on another mount reads as ever; as the hung reads
// return, reads from the hung mount work again. Not parallel: it swaps
// stuckByMount's mount lookup.
func TestAbandonedReadsAreCapped(t *testing.T) {
	var logged bytes.Buffer
	was := probeLog.Load()
	SetLogger(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { probeLog.Store(was) })
	hang := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(hang) }) }
	t.Cleanup(release)
	// Two mounts: the hung share (a folder of its own) and every other path.
	share := t.TempDir()
	hungKey, otherKey := t.Name()+":hung", t.Name()+":other"
	t.Cleanup(stuckByMount.SetMount(func(p string) (string, string) {
		if strings.HasPrefix(p, share) {
			return hungKey, hungKey
		}
		return otherKey, otherKey
	}))
	hung := stuckByMount.For(filepath.Join(share, "any.mp3"))

	src := bytes.NewReader(make([]byte, 1<<20))
	for hung.n.Load() < maxAbandonedReads {
		b := newBlockFile(slowFile{r: src, hang: hang}, 1<<20)
		b.stuck = hung
		ctx, cancel := context.WithTimeoutCause(context.Background(), time.Millisecond, errReadDeadline)
		why := b.bounded(ctx, func() { b.bytesAt(0, 16) })
		cancel()
		if !timedOutReason(why) {
			t.Fatalf("a hung read: why = %q, want it given up at its deadline", why)
		}
	}
	if n := hung.n.Load(); n != maxAbandonedReads {
		t.Fatalf("abandoned reads = %d, want the cap, %d", n, maxAbandonedReads)
	}

	// Saturated: a missing file on the hung share is not opened (no OpenErr),
	// no ffprobe runs (no ProbeErr), nothing is retried (no ProbeTimedOut), and
	// it takes no time.
	start := time.Now()
	for range 3 {
		m, err := ExtractTimeout(context.Background(), filepath.Dir(filepath.Join(share, "missing.mp3")), filepath.Join(share, "missing.mp3"), "/no/such/ffprobe", time.Second)
		if err != nil || m.OpenErr != nil || !m.TagsUnread() || !m.ReadRefused() || m.ProbeErr != nil || m.ProbeTimedOut() || m.Duration != 0 {
			t.Fatalf("saturated read = %+v (err %v), want it failed fast, tags unread", m, err)
		}
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("saturated reads took %v, want them failed fast", d)
	}
	if n := strings.Count(logged.String(), "reads stopped answering"); n != 1 || !strings.Contains(logged.String(), hungKey) {
		t.Errorf("logged the cap %d times, want once, naming the mount:\n%s", n, logged.String())
	}
	// Another mount reads as ever while that one is hung.
	if m := ExtractTags(t.Context(), filepath.Dir(fixture("mp3-v23-chap.mp3")), fixture("mp3-v23-chap.mp3"), ProbeTimeout); m.TagsUnread() || m.Title == "" {
		t.Errorf("a file on another mount = %+v, want it read", m)
	}
	if n := stuckByMount.For(fixture("mp3-v23-chap.mp3")).n.Load(); n != 0 {
		t.Errorf("the other mount counts %d abandoned reads, want none", n)
	}

	// The share answers: each abandoned read returns and frees its place.
	release()
	deadline := time.Now().Add(5 * time.Second)
	for hung.n.Load() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("abandoned reads = %d after they returned, want 0", hung.n.Load())
		}
		time.Sleep(time.Millisecond)
	}
	t.Cleanup(stuckByMount.SetMount(func(string) (string, string) { return hungKey, hungKey })) // the fixture on the share that came back
	m, err := Extract(fixture("mp3-v23-chap.mp3"), "")
	if err != nil || m.TagsUnread() || m.Duration <= 0 {
		t.Errorf("read after the hung reads returned = %+v (err %v), want it read", m, err)
	}
	if hung.logged.Load() {
		t.Error("the cap's log is still marked: a later hit would not be logged")
	}
}

// TestWaitReadThatReturnsIsNotAbandoned: a read that returns in time leaves no
// abandoned read counted.
func TestWaitReadThatReturnsIsNotAbandoned(t *testing.T) {
	t.Parallel()
	b := newBlockFile(bytes.NewReader(make([]byte, 1<<16)), 1<<16)
	b.stuck = &stuckReads{} // its own count: no other test's reads move it
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if why := b.bounded(ctx, func() { b.bytesAt(0, 16) }); why != "" {
		t.Fatalf("why = %q, want the read done", why)
	}
	if n := b.stuck.n.Load(); n != 0 {
		t.Errorf("abandoned reads = %d after a read that returned", n)
	}
}

// A file whose open does not answer in its time is not given to ffprobe
// after it (its open would hang the same way, and a book read on demand
// would wait out a second probe's time): the read is cut short, its tags
// unread and its length timed out, ffprobe never run. Once the share
// answers, the same file is read. Not parallel: HoldOpensForTests swaps the
// mount lookup.
func TestNoFFprobeAfterAnOpenThatDidNotAnswer(t *testing.T) {
	probe, log := fakeFFprobe(t, "8.1.3", false)
	dir := t.TempDir()
	path := filepath.Join(dir, "book.m4b")
	src, err := os.ReadFile(fixture("m4b-aac-chap.m4b"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, src, 0o644); err != nil {
		t.Fatal(err)
	}
	release := HoldOpensForTests(path)
	defer release()
	start := time.Now()
	md, err := ExtractTimeout(t.Context(), filepath.Dir(path), path, probe, 200*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if n := runs(t, log); n != 0 || !md.TagsUnread() || !md.ProbeTimedOut() || md.Duration != 0 {
		t.Errorf("a held open: %d ffprobe runs, tags unread %t, timed out %t, duration %v; want none, true, true, 0",
			n, md.TagsUnread(), md.ProbeTimedOut(), md.Duration)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("the read took %v, want it cut short at its time", took)
	}
	release()
	if md, err := ExtractTimeout(t.Context(), filepath.Dir(path), path, probe, ProbeTimeout); err != nil || md.TagsUnread() || md.ProbeTimedOut() || md.Duration <= 0 {
		t.Errorf("the file once the share answers = %+v (%v), want it read", md, err)
	}
}
