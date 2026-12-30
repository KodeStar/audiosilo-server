//go:build unix

package metadata

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A FIFO named as audio is never waited for nor read (server#360): with no
// writer its open would wait for one, with a writer that never writes its
// reads would. Either way it is no regular file, at once: an OpenErr (a known
// bad file, its tags not "unread" as a read cut short is), no ffprobe run, no
// fingerprint.
func TestFIFOIsNotRead(t *testing.T) {
	t.Parallel()
	for _, writer := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "book.mp3")
		if err := unix.Mkfifo(path, 0o644); err != nil {
			t.Skipf("no FIFO here: %v", err)
		}
		if writer {
			w, err := os.OpenFile(path, os.O_RDWR, 0)
			if err != nil {
				t.Skipf("can't hold the FIFO open: %v", err)
			}
			t.Cleanup(func() { _ = w.Close() })
		}
		start := time.Now()
		m, err := ExtractTimeout(context.Background(), filepath.Dir(path), path, "/no/such/ffprobe", time.Minute)
		if err != nil || !errors.Is(m.OpenErr, ErrNotRegular) || m.TagsUnread() || m.ProbeErr != nil {
			t.Errorf("writer %v: FIFO read = %+v (err %v), want it not a regular file, no ffprobe", writer, m, err)
		}
		if fp := Fingerprint(context.Background(), filepath.Dir(path), path, time.Minute); fp != "" {
			t.Errorf("writer %v: FIFO fingerprint = %q, want none", writer, fp)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Errorf("writer %v: the FIFO took %v, want it turned away at once", writer, d)
		}
	}
}
