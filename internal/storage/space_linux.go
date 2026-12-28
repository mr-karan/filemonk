package storage

import "syscall"

// blockSize is the unit of the block counts. Bsize is the preferred size of a
// read, which is larger on some network and FUSE filesystems.
func blockSize(stat syscall.Statfs_t) int64 {
	if stat.Frsize > 0 {
		return int64(stat.Frsize)
	}
	return int64(stat.Bsize)
}
