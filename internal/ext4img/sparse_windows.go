//go:build windows

package ext4img

import (
	"os"

	"golang.org/x/sys/windows"
)

// setSparse marks the file sparse. NTFS only leaves a range unallocated
// when the flag is set before the length is extended; without it
// SetEndOfFile allocates the whole file.
func setSparse(f *os.File) error {
	var n uint32
	return windows.DeviceIoControl(windows.Handle(f.Fd()), windows.FSCTL_SET_SPARSE, nil, 0, nil, 0, &n, nil)
}
