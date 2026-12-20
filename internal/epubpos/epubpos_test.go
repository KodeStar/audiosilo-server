package epubpos

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// openFixture opens testdata/name as a Book.
func openFixture(t *testing.T, name string) *Book {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Open(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("open %s: %v", name, err)
	}
	return b
}

// spikeRoundTrips are the 20 XPointers KOReader 2026.07.1 pushed in the B0
// spike (run/roundtrip.txt) and the CFIs foliate-js resolved to the text
// KOReader showed at the top of that page (run/foliate-check.txt).
var spikeRoundTrips = []struct{ book, xpointer, cfi string }{
	{"pg11.epub", "/body/DocFragment[3]/body/div.0", "epubcfi(/6/6!/4/2)"},
	{"pg11.epub", "/body/DocFragment[3]/body/div/p[10]/text().561", "epubcfi(/6/6!/4/2/22/1:561)"},
	{"pg11.epub", "/body/DocFragment[9]/body/div.0", "epubcfi(/6/18!/4/2)"},
	{"pg11.epub", "/body/DocFragment[9]/body/div/p[44]/text().44", "epubcfi(/6/18!/4/2/90/1:44)"},
	{"pg215.epub", "/body/DocFragment[4]/body/div.0", "epubcfi(/6/8!/4/2)"},
	{"pg215.epub", "/body/DocFragment[4]/body/div/p[5]/text().715", "epubcfi(/6/8!/4/2/12/1:715)"},
	{"pg215.epub", "/body/DocFragment[8]/body/div/p[11]/text().531", "epubcfi(/6/16!/4/2/24/1:531)"},
	{"pg84.epub", "/body/DocFragment[5]/body/div.0", "epubcfi(/6/10!/4/2)"},
	{"pg84.epub", "/body/DocFragment[5]/body/div/p[4]/text()[1].974", "epubcfi(/6/10!/4/2/10/1:974)"},
	{"pg84.epub", "/body/DocFragment[5]/body/div/p[8]/text().712", "epubcfi(/6/10!/4/2/18/1:712)"},
	{"pg84.epub", "/body/DocFragment[21]/body/div/p[12]/text().650", "epubcfi(/6/42!/4/2/26/1:650)"},
	{"pg84.epub", "/body/DocFragment[32]/body/footer/div[43]/text().242", "epubcfi(/6/64!/4/2/92/1:242)"},
	{"pg215.epub", "/body/DocFragment[1]/body/div/svg.0", "epubcfi(/6/2!/4/2/2)"},
	{"pg215.epub", "/body/DocFragment[3]/body/div/p[4]/text().608", "epubcfi(/6/6!/4/2/10/1:608)"},
	{"pg215.epub", "/body/DocFragment[10]/body/footer/div[42]/text().140", "epubcfi(/6/20!/4/2/90/1:140)"},
	// The stress EPUB: whitespace runs collapsed, comment-split text nodes, a
	// block's leading whitespace dropped.
	{"stress.epub", "/body/DocFragment[1]/body/section/p[7]/text()[4].39", "epubcfi(/6/2!/4/2/16/5:46)"},
	{"stress.epub", "/body/DocFragment[1]/body/section/p[14]/text()[1].1", "epubcfi(/6/2!/4/2/30/1:7)"},
	{"stress.epub", "/body/DocFragment[1]/body/section/p[20]/text()[4].145", "epubcfi(/6/2!/4/2/42/5:165)"},
	{"stress.epub", "/body/DocFragment[1]/body/section/p[27]/text()[4].39", "epubcfi(/6/2!/4/2/56/5:46)"},
	{"stress.epub", "/body/DocFragment[2]/body/section/h1/text().0", "epubcfi(/6/4!/4/2/2/1:0)"},
}

// TestSpikeRoundTrips: each XPointer KOReader sent converts to the CFI
// foliate-js lands on, and back to the identical string.
func TestSpikeRoundTrips(t *testing.T) {
	t.Parallel()
	books := map[string]*Book{}
	for _, v := range spikeRoundTrips {
		if books[v.book] == nil {
			books[v.book] = openFixture(t, v.book)
		}
		b := books[v.book]
		got, err := b.ToCFI(v.xpointer)
		if err != nil || got != v.cfi {
			t.Errorf("%s ToCFI(%s) = %q, %v; want %q", v.book, v.xpointer, got, err, v.cfi)
			continue
		}
		back, err := b.ToXPointer(got)
		if err != nil || back != v.xpointer {
			t.Errorf("%s ToXPointer(%s) = %q, %v; want %q", v.book, got, back, err, v.xpointer)
		}
	}
	if len(spikeRoundTrips) != 20 {
		t.Errorf("%d vectors, want the spike's 20", len(spikeRoundTrips))
	}
}

// TestFoliateCFIForms: the CFIs foliate's relocate reports carry element id
// assertions, a range or a side bias; each names the same place.
func TestFoliateCFIForms(t *testing.T) {
	t.Parallel()
	pg11, stress := openFixture(t, "pg11.epub"), openFixture(t, "stress.epub")
	for _, c := range []struct {
		b         *Book
		cfi, want string
	}{
		{pg11, "epubcfi(/6/6!/4/2[pgepubid00003]/22/1:561)", "/body/DocFragment[3]/body/div/p[10]/text().561"},
		{pg11, "epubcfi(/6/6[x]!/4[b]/2[pgepubid00003]/22/1:561[Do^]bats;s=a])", "/body/DocFragment[3]/body/div/p[10]/text().561"},
		{pg11, "epubcfi(/6/6!/4/2[pgepubid00003],/22/1:561,/22/1:600)", "/body/DocFragment[3]/body/div/p[10]/text().561"},
		{pg11, "epubcfi(/6/6!/4/2[pgepubid00003])", "/body/DocFragment[3]/body/div.0"},
		{stress, "epubcfi(/6/2!/4/2[ch1]/16[c1p7]/5:46)", "/body/DocFragment[1]/body/section/p[7]/text()[4].39"},
		{stress, "epubcfi(/6/4!/4/2[ch2]/2/1:0)", "/body/DocFragment[2]/body/section/h1/text().0"},
	} {
		if got, err := c.b.ToXPointer(c.cfi); err != nil || got != c.want {
			t.Errorf("ToXPointer(%s) = %q, %v; want %q", c.cfi, got, err, c.want)
		}
	}
}

// TestLongXPointerForm: newer crengine writes every [1]; it reads as the short
// form, and the CFI's way back writes the short one.
func TestLongXPointerForm(t *testing.T) {
	t.Parallel()
	b := openFixture(t, "pg84.epub")
	for long, short := range map[string]string{
		"/body[1]/DocFragment[21]/body[1]/div[1]/p[12]/text()[1].650": "/body/DocFragment[21]/body/div/p[12]/text().650",
		"/body[1]/DocFragment[5]/body[1]/div[1].0":                    "/body/DocFragment[5]/body/div.0",
	} {
		cfi, err := b.ToCFI(long)
		if err != nil {
			t.Errorf("ToCFI(%s): %v", long, err)
			continue
		}
		if want, _ := b.ToCFI(short); cfi != want {
			t.Errorf("ToCFI(%s) = %s, want %s", long, cfi, want)
		}
		if back, err := b.ToXPointer(cfi); err != nil || back != short {
			t.Errorf("ToXPointer(%s) = %q, %v; want %q", cfi, back, err, short)
		}
	}
}

// TestLanding: a CFI the reader saved, never visited in KOReader, lands where
// KOReader showed its text (spike section 3, Landing).
func TestLanding(t *testing.T) {
	t.Parallel()
	b := openFixture(t, "pg84.epub")
	if got, err := b.ToXPointer("epubcfi(/6/32!/4/2/14/1:200)"); err != nil || got != "/body/DocFragment[16]/body/div/p[6]/text().200" {
		t.Errorf("landing = %q, %v", got, err)
	}
}

// TestXPointerAt: a fraction becomes a real place (KOReader ignores a bare
// percentage), and the ends of the book are its first and last text.
func TestXPointerAt(t *testing.T) {
	t.Parallel()
	b := openFixture(t, "pg84.epub")
	if got, err := b.XPointerAt(0.5); err != nil || got != "/body/DocFragment[21]/body/div/p[8]/text().39" {
		t.Errorf("XPointerAt(0.5) = %q, %v", got, err)
	}
	for _, f := range []float64{0, -1, 0.0001, 0.25, 0.999, 1, 2} {
		x, err := b.XPointerAt(f)
		if err != nil {
			t.Errorf("XPointerAt(%v): %v", f, err)
			continue
		}
		// Always a place KOReader can open: it converts exactly.
		if _, err := b.ToCFI(x); err != nil {
			t.Errorf("XPointerAt(%v) = %q, which doesn't resolve: %v", f, x, err)
		}
	}
	first, _ := b.XPointerAt(0)
	if under, _ := b.XPointerAt(-1); under != first || !strings.HasSuffix(first, ".0") {
		t.Errorf("XPointerAt(0) = %q, XPointerAt(-1) = %q; want the first text's start for both", first, under)
	}
	last, _ := b.XPointerAt(1)
	if over, _ := b.XPointerAt(2); over != last || !strings.HasPrefix(last, "/body/DocFragment[32]/") {
		t.Errorf("XPointerAt(1) = %q, XPointerAt(2) = %q; want the last text's end for both", last, over)
	}
	if _, err := b.XPointerAt(math.NaN()); !errors.Is(err, ErrUnresolved) {
		t.Errorf("XPointerAt(NaN): %v, want ErrUnresolved", err)
	}
}

// TestSpineStart: a place that doesn't resolve exactly falls back to the start
// of its spine item, both ways; one outside the spine doesn't resolve.
func TestSpineStart(t *testing.T) {
	t.Parallel()
	b := openFixture(t, "pg84.epub")
	for x, want := range map[string]string{
		"/body/DocFragment[21]/body/div/p[999]/text().5": "epubcfi(/6/42!/4/2)",
		"/body[1]/DocFragment[5]/body[1]/nav/x.3":        "epubcfi(/6/10!/4/2)",
		"/body/DocFragment[21].0":                        "epubcfi(/6/42!/4/2)",
	} {
		if got, err := b.SpineStartCFI(x); err != nil || got != want {
			t.Errorf("SpineStartCFI(%s) = %q, %v; want %q", x, got, err, want)
		}
	}
	for c, want := range map[string]string{
		"epubcfi(/6/42!/4/2/999/1:5)":     "/body/DocFragment[21]/body/div.0",
		"epubcfi(/6/42!/4/2/26/1:999999)": "/body/DocFragment[21]/body/div.0",
		"epubcfi(/6/10!/junk)":            "/body/DocFragment[5]/body/div.0",
	} {
		if got, err := b.SpineStartXPointer(c); err != nil || got != want {
			t.Errorf("SpineStartXPointer(%s) = %q, %v; want %q", c, got, err, want)
		}
		// The start converts exactly.
		if x, _ := b.SpineStartXPointer(c); x != "" {
			if _, err := b.ToCFI(x); err != nil {
				t.Errorf("the spine start %q doesn't resolve: %v", x, err)
			}
		}
	}
	for _, x := range []string{"/body/DocFragment[999]/body/div.0", "/body/DocFragment[0]/body.0", "garbage", ""} {
		if _, err := b.SpineStartCFI(x); !errors.Is(err, ErrUnresolved) {
			t.Errorf("SpineStartCFI(%q): %v, want ErrUnresolved", x, err)
		}
	}
	for _, c := range []string{"epubcfi(/6/200!/4/2)", "epubcfi(/4/2!/4/2)", "epubcfi(/6/3!/4)", "/6/42!/4/2", ""} {
		if _, err := b.SpineStartXPointer(c); !errors.Is(err, ErrUnresolved) {
			t.Errorf("SpineStartXPointer(%q): %v, want ErrUnresolved", c, err)
		}
	}
}

// TestUnresolved: what KOReader pushes back after a bad pull (spike: "",
// "garbage", p[999], a CFI string) and other malformed places never convert.
func TestUnresolved(t *testing.T) {
	t.Parallel()
	b := openFixture(t, "pg84.epub")
	for _, x := range []string{
		"", "garbage", "epubcfi(/6/42!/4/2/26/1:650)",
		"/body/DocFragment[21]/body/div/p[999]/text().0",
		"/body/DocFragment[21]/body/div/p[12]/text().999999",
		"/body/DocFragment[21]/body/div/p[12]/text()[2].0",
		"/body/DocFragment[21]/body/div/p[0]/text().0",
		"/body/DocFragment[21]/body/div/p[12]/text().-1",
		"/body/DocFragment[21]/body/div/p[12]/text().+1",
		"/body/DocFragment[21]/body/div/p[12]/text().x",
		"/body/DocFragment[99]/body/div.0",
		"/body/DocFragment[21]/div/p.0",
		"/html/DocFragment[21]/body/div.0",
		"/body/DocFragment[21]/body/div/p[12]/<script>.0",
	} {
		if got, err := b.ToCFI(x); !errors.Is(err, ErrUnresolved) {
			t.Errorf("ToCFI(%q) = %q, %v; want ErrUnresolved", x, got, err)
		}
	}
	for _, c := range []string{
		"", "garbage", "/body/DocFragment[21]/body/div.0",
		"epubcfi(/6/42!/4/2/26/1:999999)", "epubcfi(/6/42!/4/2/999)", "epubcfi(/6/42!/4/0)",
		"epubcfi(/6/42!/4/2/26/1/1:0)", "epubcfi(/6/42!/4/2/26/3:0)", "epubcfi(/6/42!)",
		"epubcfi(/6/42/4/2)", "epubcfi(/6/42!/4!/2)", "epubcfi(/6/42!/4/2/26/1:5:6)",
		"epubcfi(/6/42!/4/2[unterminated)", "epubcfi(/6/42!/4/2,/26/1:0)", "epubcfi(/6/999!/4/2)",
		"epubcfi(/6/42!/2/2)", "epubcfi(/6/42!/4/2/26/1:650", "epubcfi(/6/41!/4/2)",
	} {
		if got, err := b.ToXPointer(c); !errors.Is(err, ErrUnresolved) {
			t.Errorf("ToXPointer(%q) = %q, %v; want ErrUnresolved", c, got, err)
		}
	}
}

// TestPositionCaps: a position past its caps is ErrTooLarge.
func TestPositionCaps(t *testing.T) {
	t.Parallel()
	b := openFixture(t, "pg84.epub")
	long := "/body/DocFragment[21]/body/div" + strings.Repeat("/p", 65) + ".0"
	if _, err := b.ToCFI(long); !errors.Is(err, ErrTooLarge) {
		t.Errorf("65 steps: %v, want ErrTooLarge", err)
	}
	huge := "/body/DocFragment[21]/body/" + strings.Repeat("x", 2048) + ".0"
	if _, err := b.ToCFI(huge); !errors.Is(err, ErrTooLarge) {
		t.Errorf("over 2048 bytes: %v, want ErrTooLarge", err)
	}
	if _, err := b.SpineStartCFI(huge); !errors.Is(err, ErrTooLarge) {
		t.Errorf("SpineStartCFI over 2048 bytes: %v, want ErrTooLarge", err)
	}
	if _, err := b.ToXPointer("epubcfi(/6/42!" + strings.Repeat("/2", 65) + ")"); !errors.Is(err, ErrTooLarge) {
		t.Errorf("a CFI of 65 steps: %v, want ErrTooLarge", err)
	}
	if _, err := b.ToXPointer("epubcfi(/6/42!/4" + strings.Repeat("[x]", 700) + ")"); !errors.Is(err, ErrTooLarge) {
		t.Errorf("a CFI over 2048 bytes: %v, want ErrTooLarge", err)
	}
}

// makeEpub is an EPUB of the chapters given (XHTML bodies), the itemrefs
// given ids when ids is set.
func makeEpub(t *testing.T, ids bool, chapters ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	write := func(name, body string) {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	write("mimetype", "application/epub+zip")
	write("META-INF/container.xml", `<?xml version="1.0"?><container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container">
<rootfiles><rootfile full-path="OEBPS/content.opf" media-type="application/oebps-package+xml"/></rootfiles></container>`)
	var manifest, spine strings.Builder
	for i, ch := range chapters {
		name := fmt.Sprintf("ch %d.xhtml", i+1)
		fmt.Fprintf(&manifest, `<item id="c%d" href="text/ch%%20%d.xhtml" media-type="application/xhtml+xml"/>`, i+1, i+1)
		id := ""
		if ids {
			id = fmt.Sprintf(` id="ir%d"`, i+1)
		}
		fmt.Fprintf(&spine, `<itemref idref="c%d"%s/>`, i+1, id)
		write("OEBPS/text/"+name, ch)
	}
	write("OEBPS/content.opf", `<?xml version="1.0"?><package xmlns="http://www.idpf.org/2007/opf" version="3.0">
<metadata/><manifest>`+manifest.String()+`</manifest><spine>`+spine.String()+`</spine></package>`)
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func openBytes(t *testing.T, data []byte) *Book {
	t.Helper()
	b, err := Open(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestConverterRules: the crengine rules the spike found, on a made book with
// itemref ids, escaped hrefs, entities, a CDATA section, a surrogate pair and an
// encoding declaration.
func TestConverterRules(t *testing.T) {
	t.Parallel()
	ch1 := `<?xml version="1.0" encoding="utf-8"?><!DOCTYPE html><html xmlns="http://www.w3.org/1999/xhtml"><head><title>t</title></head><body>
<section>
  <p>  alpha
     bravo&nbsp;charlie</p>
  <p>golf<!-- c -->hotel <i>india</i> <b>juliet</b></p>
  <p>🎧 kilo <![CDATA[lima]]> mike</p>
  <span>  </span>
</section></body></html>`
	b := openBytes(t, makeEpub(t, true, ch1, `<html><head/><body><div><p>two</p></div></body></html>`))
	for _, c := range []struct{ x, cfi string }{
		// A leading whitespace run is one character; the run after "alpha"
		// collapses too: crengine offset 8 is "b" of bravo (raw 14).
		{"/body/DocFragment[1]/body/section/p[1]/text().8", "epubcfi(/6/2[ir1]!/4/2/2/1:14)"},
		{"/body/DocFragment[1]/body/section/p[1]/text().0", "epubcfi(/6/2[ir1]!/4/2/2/1:0)"},
		// A comment splits the text: text()[2] is "hotel ", one CFI chunk with
		// "golf" (offset 4 + 2).
		{"/body/DocFragment[1]/body/section/p[2]/text()[2].2", "epubcfi(/6/2[ir1]!/4/2/4/1:6)"},
		// The space between </i> and <b> is a text node of its own.
		{"/body/DocFragment[1]/body/section/p[2]/text()[3].1", "epubcfi(/6/2[ir1]!/4/2/4/3:1)"},
		{"/body/DocFragment[1]/body/section/p[2]/b/text().3", "epubcfi(/6/2[ir1]!/4/2/4/4/1:3)"},
		// The emoji is two UTF-16 units for the CFI and one character for
		// crengine; a CDATA section is part of its text node.
		{"/body/DocFragment[1]/body/section/p[3]/text().8", "epubcfi(/6/2[ir1]!/4/2/6/1:9)"},
		// An element point inside: its child's start (golf, hotel, <i>).
		{"/body/DocFragment[1]/body/section/p[2].2", "epubcfi(/6/2[ir1]!/4/2/4/2)"},
		{"/body/DocFragment[2]/body/div/p/text().1", "epubcfi(/6/4[ir2]!/4/2/2/1:1)"},
	} {
		got, err := b.ToCFI(c.x)
		if err != nil || got != c.cfi {
			t.Errorf("ToCFI(%s) = %q, %v; want %q", c.x, got, err, c.cfi)
			continue
		}
		back, err := b.ToXPointer(got)
		want := c.x
		if c.x == "/body/DocFragment[1]/body/section/p[2].2" {
			want = "/body/DocFragment[1]/body/section/p[2]/i.0" // the same place, as the child
		}
		if err != nil || back != want {
			t.Errorf("ToXPointer(%s) = %q, %v; want %q", got, back, err, want)
		}
	}
	// Inside a whitespace run, the run's one character.
	if got, err := b.ToXPointer("epubcfi(/6/2!/4/2/2/1:11)"); err != nil || got != "/body/DocFragment[1]/body/section/p[1]/text().6" {
		t.Errorf("mid-run = %q, %v", got, err)
	}
	// The section's leading whitespace node crengine drops: its parent's start.
	if got, err := b.ToXPointer("epubcfi(/6/2!/4/2/1:1)"); err != nil || got != "/body/DocFragment[1]/body/section.0" {
		t.Errorf("a dropped node = %q, %v", got, err)
	}
	// A whitespace-only text node first in an inline element is kept.
	if got, err := b.ToCFI("/body/DocFragment[1]/body/section/span/text().0"); err != nil || got != "epubcfi(/6/2[ir1]!/4/2/8/1:0)" {
		t.Errorf("an inline's whitespace = %q, %v", got, err)
	}
	// The spine start of a body that holds a section.
	if got, err := b.SpineStartXPointer("epubcfi(/6/2[ir1]!/4/2/99)"); err != nil || got != "/body/DocFragment[1]/body/section.0" {
		t.Errorf("spine start = %q, %v", got, err)
	}
}

// TestSentenceSpans: a chapter as the Bridge's narration EPUB lays it out
// (audiosilo-bridge internal/narration: each sentence in a span with an id, a
// space between two) converts both ways, inside the spans and between them.
func TestSentenceSpans(t *testing.T) {
	t.Parallel()
	b := openBytes(t, makeEpub(t, false, `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE html>
<html xmlns="http://www.w3.org/1999/xhtml" xmlns:epub="http://www.idpf.org/2007/ops" lang="en" xml:lang="en">
<head>
<meta charset="UTF-8"/>
<title>One</title>
<link rel="stylesheet" type="text/css" href="../style.css"/>
</head>
<body>
<h1>One</h1>
<p><span id="as-1">Only one here.</span></p>
<p><span id="as-2">It was a &quot;dark&quot; &amp; stormy night!</span> <span id="as-3">“🎧 on,” she said.</span> <span id="as-4">Then quiet.</span></p>
</body>
</html>
`))
	const p1, p2 = "/body/DocFragment[1]/body/p[1]", "/body/DocFragment[1]/body/p[2]"
	for _, c := range []struct{ name, x, cfi, written string }{
		{"the heading", "/body/DocFragment[1]/body/h1/text().0", "epubcfi(/6/2!/4/2/1:0)", "epubcfi(/6/2!/4/2/1:0)"},
		{"a paragraph's only sentence", p1 + "/span/text().5", "epubcfi(/6/2!/4/4/2/1:5)", "epubcfi(/6/2!/4/4/2[as-1]/1:5)"},
		{"a first sentence, past the escapes", p2 + "/span[1]/text().18", "epubcfi(/6/2!/4/6/2/1:18)", "epubcfi(/6/2!/4/6/2[as-2]/1:18)"},
		{"a first sentence's end", p2 + "/span[1]/text().31", "epubcfi(/6/2!/4/6/2/1:31)", "epubcfi(/6/2!/4/6/2[as-2]/1:31)"},
		{"the space after it", p2 + "/text()[1].0", "epubcfi(/6/2!/4/6/3:0)", "epubcfi(/6/2!/4/6/3:0)"},
		{"the next space's end", p2 + "/text()[2].1", "epubcfi(/6/2!/4/6/5:1)", "epubcfi(/6/2!/4/6/5:1)"},
		{"a second sentence, past a surrogate pair", p2 + "/span[2]/text().3", "epubcfi(/6/2!/4/6/4/1:4)", "epubcfi(/6/2!/4/6/4[as-3]/1:4)"},
		{"a last sentence", p2 + "/span[3]/text().5", "epubcfi(/6/2!/4/6/6/1:5)", "epubcfi(/6/2!/4/6/6[as-4]/1:5)"},
		// The reader's page starting at a whole sentence, and the paragraph's start.
		{"a sentence's element", p2 + "/span[2].0", "epubcfi(/6/2!/4/6/4)", "epubcfi(/6/2!/4/6,/4[as-3],/6[as-4]/1:11)"},
		{"a paragraph", p2 + ".0", "epubcfi(/6/2!/4/6)", "epubcfi(/6/2!/4/6)"},
	} {
		// KOReader's push, and its way back.
		if got, err := b.ToCFI(c.x); err != nil || got != c.cfi {
			t.Errorf("%s: ToCFI(%s) = %q, %v; want %q", c.name, c.x, got, err, c.cfi)
		}
		// The CFI as ToCFI writes it and as foliate-js does, its ids asserted.
		for _, cfi := range []string{c.cfi, c.written} {
			if got, err := b.ToXPointer(cfi); err != nil || got != c.x {
				t.Errorf("%s: ToXPointer(%s) = %q, %v; want %q", c.name, cfi, got, err, c.x)
			}
		}
	}
	// A sentence of the read-along map, a range over one span, is its start.
	if got, err := b.ToXPointer("epubcfi(/6/2!/4/6/4[as-3],/1:0,/1:17)"); err != nil || got != p2+"/span[2]/text().0" {
		t.Errorf("a map's sentence = %q, %v", got, err)
	}
	// A fraction lands in a sentence, never in the space between two.
	for _, f := range []float64{0.2, 0.5, 0.7, 0.9, 1} {
		x, err := b.XPointerAt(f)
		if err != nil || !strings.Contains(x, "/span") {
			t.Errorf("XPointerAt(%v) = %q, %v", f, x, err)
		} else if _, err := b.ToCFI(x); err != nil {
			t.Errorf("XPointerAt(%v) = %q, which doesn't resolve: %v", f, x, err)
		}
	}
}

// TestLatin1Item: a spine item declaring another encoding is decoded first.
func TestLatin1Item(t *testing.T) {
	t.Parallel()
	ch := append([]byte(`<?xml version="1.0" encoding="iso-8859-1"?><html><head/><body><p>caf`), 0xe9, ' ', 'x', '<', '/', 'p', '>')
	ch = append(ch, []byte(`</body></html>`)...)
	b := openBytes(t, makeEpub(t, false, string(ch)))
	if got, err := b.ToCFI("/body/DocFragment[1]/body/p/text().5"); err != nil || got != "epubcfi(/6/2!/4/2/1:5)" {
		t.Errorf("ToCFI = %q, %v", got, err)
	}
}

// TestBookCaps: a spine item over its cap, a spine too long, nesting too deep
// and a whole book over XPointerAt's budget are ErrTooLarge; a zip that isn't
// an EPUB doesn't open.
func TestBookCaps(t *testing.T) {
	t.Parallel()
	big := "<html><body><p>" + strings.Repeat("x", maxItem) + "</p></body></html>"
	b := openBytes(t, makeEpub(t, false, big))
	if _, err := b.ToCFI("/body/DocFragment[1]/body/p/text().0"); !errors.Is(err, ErrTooLarge) {
		t.Errorf("a spine item over 16 MiB: %v", err)
	}
	if _, err := b.XPointerAt(0.5); !errors.Is(err, ErrTooLarge) {
		t.Errorf("XPointerAt over a spine item's cap: %v", err)
	}
	five := "<html><body><p>" + strings.Repeat("y ", 6<<20) + "</p></body></html>" // 12 MiB each
	b = openBytes(t, makeEpub(t, false, five, five, five, five, five, five))
	if _, err := b.ToCFI("/body/DocFragment[6]/body/p/text().0"); err != nil {
		t.Errorf("one item under its cap: %v", err)
	}
	if _, err := b.XPointerAt(0.9); !errors.Is(err, ErrTooLarge) {
		t.Errorf("XPointerAt over 64 MiB: %v", err)
	}
	// A few kilobytes of deflated markup that would parse into a million nodes
	// and more: refused at the node cap, never built.
	bomb := "<html><body><p>" + strings.Repeat("<a/>", maxNodes) + "</p></body></html>"
	b = openBytes(t, makeEpub(t, false, bomb))
	if _, err := b.ToCFI("/body/DocFragment[1]/body/p/a.0"); !errors.Is(err, ErrTooLarge) {
		t.Errorf("a spine item of %d elements: %v", maxNodes, err)
	}
	// Attributes count as nodes; under the limit a document parses.
	for _, c := range []struct {
		doc   string
		limit int
		ok    bool
	}{
		{`<html><body><p a="1" b="2">x</p></body></html>`, 6, true},
		{`<html><body><p a="1" b="2">x</p></body></html>`, 5, false},
		{`<html><body>` + strings.Repeat("<p>x</p>", 10) + `</body></html>`, 21, false},
	} {
		_, used, err := parseXMLWithin([]byte(c.doc), c.limit)
		if c.ok != (err == nil) || (!c.ok && !errors.Is(err, ErrTooLarge)) || used == 0 {
			t.Errorf("parseXMLWithin(%q, %d) = %d nodes, %v", c.doc, c.limit, used, err)
		}
	}
	deep := "<html><body>" + strings.Repeat("<div>", 300) + "x" + strings.Repeat("</div>", 300) + "</body></html>"
	b = openBytes(t, makeEpub(t, false, deep))
	if _, err := b.ToCFI("/body/DocFragment[1]/body/div.0"); !errors.Is(err, ErrTooLarge) {
		t.Errorf("300 deep: %v", err)
	}
	long := make([]string, maxSpine+1)
	for i := range long {
		long[i] = "<html><body/></html>"
	}
	if data := makeEpub(t, false, long...); !errors.Is(openErr(data), ErrTooLarge) {
		t.Errorf("a spine of %d: not ErrTooLarge", len(long))
	}
	for name, data := range map[string][]byte{"not a zip": []byte("nope"), "no container": zipOf(t, "mimetype", "x")} {
		if err := openErr(data); !errors.Is(err, ErrUnresolved) {
			t.Errorf("%s: %v, want ErrUnresolved", name, err)
		}
	}
	if _, err := openBytes(t, makeEpub(t, false, "<html><body><p> </p></body></html>")).XPointerAt(0.5); !errors.Is(err, ErrUnresolved) {
		t.Errorf("a book with no text: %v", err)
	}
}

// TestManyTextPieces: a text node the decoder hands over in many pieces (CDATA
// sections back to back) is read in linear time, as one node.
func TestManyTextPieces(t *testing.T) {
	t.Parallel()
	const n = 200000
	item := "<html><head/><body><p>" + strings.Repeat("<![CDATA[x]]>", n) + "</p></body></html>"
	b := openBytes(t, makeEpub(t, false, item))
	start := time.Now()
	got, err := b.ToCFI(fmt.Sprintf("/body/DocFragment[1]/body/p/text().%d", n-1))
	if want := fmt.Sprintf("epubcfi(/6/2!/4/2/1:%d)", n-1); err != nil || got != want {
		t.Fatalf("ToCFI = %q, %v; want %q", got, err, want)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("%d pieces took %v", n, d)
	}
}

// TestCFIAssertionEscaped: an itemref id holding a CFI's special characters is
// escaped in the CFI written (and read back past), and one too long is left out.
func TestCFIAssertionEscaped(t *testing.T) {
	t.Parallel()
	b := openBytes(t, makeEpub(t, true, `<html><head/><body><p>one</p></body></html>`))
	b.spineIDs[0] = "a,b]c^d"
	got, err := b.ToCFI("/body/DocFragment[1]/body/p/text().1")
	if want := "epubcfi(/6/2[a^,b^]c^^d]!/4/2/1:1)"; err != nil || got != want {
		t.Fatalf("ToCFI = %q, %v; want %q", got, err, want)
	}
	if back, err := b.ToXPointer(got); err != nil || back != "/body/DocFragment[1]/body/p/text().1" {
		t.Errorf("ToXPointer(%s) = %q, %v", got, back, err)
	}
	b.spineIDs[0] = strings.Repeat("i", maxAssertion+1)
	if got, err := b.ToCFI("/body/DocFragment[1]/body/p/text().1"); err != nil || got != "epubcfi(/6/2!/4/2/1:1)" {
		t.Errorf("a long id: ToCFI = %q, %v", got, err)
	}
}

// openErr is Open's error on data.
func openErr(data []byte) error {
	_, err := Open(bytes.NewReader(data), int64(len(data)))
	return err
}

// zipOf is a zip of one entry.
func zipOf(t *testing.T, name, body string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create(name)
	_, _ = w.Write([]byte(body))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestConcurrentUse: one Book serves conversions on several goroutines.
func TestConcurrentUse(t *testing.T) {
	t.Parallel()
	b := openFixture(t, "pg84.epub")
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			v := spikeRoundTrips[7+i%5] // pg84's vectors
			if got, err := b.ToCFI(v.xpointer); err != nil || got != v.cfi {
				t.Errorf("concurrent ToCFI(%s) = %q, %v", v.xpointer, got, err)
			}
		})
	}
	wg.Wait()
}

// CFIBefore orders two places of one spine item by their CFIs alone, whatever
// assertions each carries; a range counts as its start, and places in two items
// (or unreadable) are in no order.
func TestCFIBefore(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"epubcfi(/6/4!/4/2)", "epubcfi(/6/4!/4/18/1:499)", true}, // a chapter's start
		{"epubcfi(/6/4!/4/18/1:499)", "epubcfi(/6/4!/4/2)", false},
		{"epubcfi(/6/4[ch02]!/4/18/1:2)", "epubcfi(/6/4!/4,/18/1:499,/24/1:107)", true},
		{"epubcfi(/6/4!/4/18/1:499)", "epubcfi(/6/4!/4,/18/1:499,/24/1:107)", false}, // the same place
		{"epubcfi(/6/4!/4/18)", "epubcfi(/6/4!/4/18/1:0)", true},                     // an element, its text
		{"epubcfi(/6/4!/4/18/1)", "epubcfi(/6/4!/4/18/1:0)", false},                  // no offset is 0
		{"epubcfi(/6/4!/4/8/1:0)", "epubcfi(/6/4!/4/18[as-42]/2/1:0)", true},         // numbers, not text
		{"epubcfi(/6/4!/4/2)", "epubcfi(/6/6!/4/18/1:499)", false},                   // another item
		{"epubcfi(/6/6!/4/2)", "epubcfi(/6/4!/4/18/1:499)", false},
		{"epubcfi(/6/4!/4/2)", "epubcfi(nonsense)", false},
		{"", "epubcfi(/6/4!/4/2)", false},
	} {
		if got := CFIBefore(tc.a, tc.b); got != tc.want {
			t.Errorf("CFIBefore(%s, %s) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}
