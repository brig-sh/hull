//go:build !windows

package ext4img

import (
	"os"
	"syscall"
)

// allocatedBytes is what the file occupies on disk.
func allocatedBytes(path string) (int64, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return fi.Sys().(*syscall.Stat_t).Blocks * 512, nil
}
