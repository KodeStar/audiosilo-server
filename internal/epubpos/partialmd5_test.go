package epubpos

import (
	"bytes"
	"errors"
	"os"
	"slices"
	"testing"
)

// TestPartialMD5Fixture: the document ids KOReader 2026.07.1 pushed for the
// spike's books (RESULTS.md section 2): a 2859-byte generated EPUB (two
// samples, the second short), Alice and Frankenstein (pg84 reaches the 256 KiB
// sample) and Call of the Wild.
func TestPartialMD5Fixture(t *testing.T) {
	for name, want := range map[string]string{
		"a.epub":     "a78b3e8fa80ece1c3de382c3d8ee4932",
		"pg11.epub":  "15dd3107f199ca36c96cde18893e6073",
		"pg84.epub":  "ae2666c78baed5346c8084413e9ce345",
		"pg215.epub": "954aa8f32e58a004a3caad6d12216386",
	} {
		data, err := os.ReadFile("testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		got, err := PartialMD5(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("PartialMD5(%s) = %s, want %s", name, got, want)
		}
	}
}

// offsetReader records the offsets read and returns zeros.
type offsetReader struct{ offs []int64 }

func (o *offsetReader) ReadAt(p []byte, off int64) (int, error) {
	o.offs = append(o.offs, off)
	clear(p)
	return len(p), nil
}

func TestPartialMD5Offsets(t *testing.T) {
	r := &offsetReader{}
	if _, err := PartialMD5(r, 1<<31); err != nil {
		t.Fatal(err)
	}
	want := []int64{0}
	for i := range 11 {
		want = append(want, 1024<<(2*i))
	}
	if !slices.Equal(r.offs, want) {
		t.Errorf("offsets = %v, want %v", r.offs, want)
	}

	// A sample at or past size is not read.
	r = &offsetReader{}
	if _, err := PartialMD5(r, 4096); err != nil {
		t.Fatal(err)
	}
	if want := []int64{0, 1024}; !slices.Equal(r.offs, want) {
		t.Errorf("offsets at size 4096 = %v, want %v", r.offs, want)
	}
}

type failingReader struct{ err error }

func (f failingReader) ReadAt([]byte, int64) (int, error) { return 0, f.err }

func TestPartialMD5ReadError(t *testing.T) {
	boom := errors.New("boom")
	if _, err := PartialMD5(failingReader{boom}, 1<<20); !errors.Is(err, boom) {
		t.Errorf("err = %v, want %v", err, boom)
	}
}
