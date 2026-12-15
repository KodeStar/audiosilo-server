package epubpos

import (
	"bytes"
	"errors"
	"os"
	"slices"
	"testing"
)

func TestPartialMD5Fixture(t *testing.T) {
	// A 2859-byte EPUB the spike generated; KOReader pushed this document id
	// for it (spike RESULTS.md). Two samples, the second short.
	data, err := os.ReadFile("testdata/a.epub")
	if err != nil {
		t.Fatal(err)
	}
	got, err := PartialMD5(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if want := "a78b3e8fa80ece1c3de382c3d8ee4932"; got != want {
		t.Errorf("PartialMD5 = %s, want %s", got, want)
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
