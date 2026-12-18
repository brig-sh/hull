// Copyright (c) 2026, NOFire AI
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build windows

package store

import (
	"io/fs"
	"path/filepath"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// fileID names a file on a volume, whatever path reaches it.
type fileID struct {
	volume uint32
	high   uint32
	low    uint32
}

// DirDiskUsage sums the space the regular files in a directory tree occupy.
//
// The size of a file is what GetCompressedFileSize reports: the bytes
// allocated to a sparse or compressed file, and the length of an ordinary
// one. A hard-linked file counts once, by volume serial number and file
// index. Symbolic links and other non-regular entries count nothing.
//
// Returns what it managed to measure, as on unix.
func DirDiskUsage(dir string) int64 {
	var total int64
	seen := make(map[fileID]bool)
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil
		}
		if id, links, ok := fileIdentity(path); ok && links > 1 {
			if seen[id] {
				return nil
			}
			seen[id] = true
		}
		if n, ok := allocatedSize(path); ok {
			total += n
		}
		return nil
	})
	return total
}

var procGetCompressedFileSize = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetCompressedFileSizeW")

// allocatedSize is GetCompressedFileSize of path: the bytes a sparse or
// compressed file occupies, the length of any other.
func allocatedSize(path string) (int64, bool) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, false
	}
	var high uint32
	low, _, callErr := procGetCompressedFileSize.Call(uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&high)))
	if uint32(low) == 0xFFFFFFFF && callErr != syscall.Errno(0) {
		return 0, false
	}
	return int64(high)<<32 | int64(uint32(low)), true
}

// fileIdentity opens path for its attributes only and returns its file ID
// and link count.
func fileIdentity(path string) (fileID, uint32, bool) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return fileID{}, 0, false
	}
	h, err := windows.CreateFile(p, windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return fileID{}, 0, false
	}
	defer func() { _ = windows.CloseHandle(h) }()
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return fileID{}, 0, false
	}
	return fileID{info.VolumeSerialNumber, info.FileIndexHigh, info.FileIndexLow}, info.NumberOfLinks, true
}
