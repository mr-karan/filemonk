//go:build linux || darwin

package storage

import (
	"fmt"
	"syscall"
)

// Space leaves out the blocks that only root may use, as df does.
func (b *LocalBackend) Space() (Space, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(b.rootDir, &stat); err != nil {
		return Space{}, fmt.Errorf("failed to read free disk space: %w", err)
	}
	block := blockSize(stat)
	free := int64(stat.Bavail) * block
	return Space{FreeBytes: free, TotalBytes: int64(stat.Blocks-stat.Bfree)*block + free}, nil
}
