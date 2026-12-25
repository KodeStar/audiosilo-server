package diskspace

import "golang.org/x/sys/unix"

// Of reports the size of the filesystem holding path and the space free to the
// server on it.
func Of(path string) (total, free uint64, ok bool) {
	var st unix.Statvfs_t
	if err := unix.Statvfs(path, &st); err != nil {
		return 0, 0, false
	}
	// statvfs counts blocks in fragment-size units.
	return st.Blocks * st.Frsize, st.Bavail * st.Frsize, true
}
