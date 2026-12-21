package epubpos

import (
	"crypto/md5" // #nosec G501 -- KOReader's document id, not a security hash
	"encoding/hex"
	"errors"
	"io"
)

// partialSample is the size of each sample PartialMD5 hashes.
const partialSample = 1024

// PartialMD5 reproduces KOReader's util.partialMD5 (frontend/util.lua), the
// "binary" document id kosync keys a place on: md5 over up to 1 KiB read at
// offsets 1024 << (2*i) for i = -1..10. LuaJIT's bit.lshift masks the shift
// count to 5 bits, so i = -1 shifts 1024 by 30 and wraps to 0: the first sample
// is at offset 0. A sample at or past size stops the loop; a short last sample
// is hashed as read. An I/O error other than io.EOF is returned.
func PartialMD5(r io.ReaderAt, size int64) (string, error) {
	h := md5.New() // #nosec G401 -- matches KOReader, not used for integrity
	buf := make([]byte, partialSample)
	for i := -1; i <= 10; i++ {
		var off int64
		if i >= 0 {
			off = partialSample << (2 * i)
		}
		if off >= size {
			break
		}
		n, err := r.ReadAt(buf, off)
		if err != nil && !errors.Is(err, io.EOF) {
			return "", err
		}
		if n == 0 {
			break
		}
		h.Write(buf[:n])
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
