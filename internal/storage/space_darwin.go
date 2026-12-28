package storage

import "syscall"

func blockSize(stat syscall.Statfs_t) int64 { return int64(stat.Bsize) }
