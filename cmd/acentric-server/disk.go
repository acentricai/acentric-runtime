package main

import "golang.org/x/sys/unix"

// diskFree is how many bytes may still be written on path's disk, and false when that cannot be
// told.
func diskFree(path string) (uint64, bool) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, false
	}
	return uint64(st.Bavail) * uint64(st.Bsize), true
}
