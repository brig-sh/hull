//go:build windows

package ext4img

import (
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var procGetCompressedFileSize = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetCompressedFileSizeW")

// allocatedBytes is what the file occupies on disk. For a sparse file
// GetCompressedFileSize reports the allocated clusters.
func allocatedBytes(path string) (int64, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	var high uint32
	low, _, e := procGetCompressedFileSize.Call(uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&high)))
	if uint32(low) == 0xFFFFFFFF && e != syscall.Errno(0) {
		return 0, e
	}
	return int64(high)<<32 | int64(uint32(low)), nil
}
