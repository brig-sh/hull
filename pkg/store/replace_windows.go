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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// renameBudget bounds how long renameRetry keeps trying. A variable so the
// tests can shorten it.
var renameBudget = 5 * time.Second

// readFileRetry is os.ReadFile, retried while the file is being replaced.
//
// A rename over a file takes the target for a moment, and an open that lands
// in that moment fails with a sharing violation instead of reading the old
// or the new content, as it would on unix. A reader of state.json would see
// a record that is there and answer "unreadable". The retry is bounded by
// renameBudget, like the writer's.
func readFileRetry(path string) ([]byte, error) {
	deadline := time.Now().Add(renameBudget)
	pause := time.Millisecond
	for {
		data, err := os.ReadFile(path)
		if err == nil || !errors.Is(err, windows.ERROR_SHARING_VIOLATION) || time.Now().After(deadline) {
			return data, err
		}
		time.Sleep(pause)
		if pause < 50*time.Millisecond {
			pause *= 2
		}
	}
}

// renameRetry renames oldpath to newpath, retrying while Windows refuses it.
//
// Go opens files without delete sharing, and NTFS will not rename a
// directory while a file below it is open, or replace a file somebody has
// open. Defender and the search indexer hold a freshly written file for a
// moment, so the refusal is usually brief: ERROR_SHARING_VIOLATION or
// ERROR_ACCESS_DENIED, retried with a growing pause for about renameBudget.
// ERROR_ACCESS_DENIED is also what a lasting denial looks like, so after
// the budget the error says it may be either. Any other error is returned
// at once.
func renameRetry(oldpath, newpath string) error {
	deadline := time.Now().Add(renameBudget)
	pause := 10 * time.Millisecond
	for {
		err := rename(oldpath, newpath)
		if err == nil {
			return nil
		}
		if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) && !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return err
		}
		if time.Now().Add(pause).After(deadline) {
			// The same two errors also mean a denial that no wait ends, so
			// the message names both causes rather than guessing one.
			return fmt.Errorf("rename %s to %s: still refused after %s, "+
				"either because a file below %s is open in another program or because access to it is denied: %w",
				oldpath, newpath, renameBudget, oldpath, err)
		}
		time.Sleep(pause)
		if pause < 250*time.Millisecond {
			pause *= 2
		}
	}
}

// rename is os.Rename, except that a file renamed within its own directory
// is renamed through a handle to the file, by its new name alone.
//
// os.Rename hands Windows the full target path, and Windows then opens the
// target's directory to add the name, asking for write access to it. A pull
// holds its staging directory locked with a handle that shares read and
// delete but not write (see lockDir), so that open fails with a sharing
// violation for as long as the pull runs, and image.json, written beside
// its final name and renamed over it, could never be put in place. A rename
// by a bare name stays in the directory the file is in, and Windows opens
// no second handle to that directory.
func rename(oldpath, newpath string) error {
	if filepath.Dir(oldpath) != filepath.Dir(newpath) {
		return os.Rename(oldpath, newpath)
	}
	if fi, err := os.Lstat(oldpath); err != nil || !fi.Mode().IsRegular() {
		return os.Rename(oldpath, newpath)
	}
	if err := renameInDir(oldpath, filepath.Base(newpath)); err != nil {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: err}
	}
	return nil
}

// fileRenameInfo is FILE_RENAME_INFORMATION. ReplaceIfExists is a BOOLEAN
// in a union with a ULONG of flags, so it takes four bytes.
type fileRenameInfo struct {
	ReplaceIfExists uint32
	RootDirectory   windows.Handle
	FileNameLength  uint32
	FileName        [1]uint16
}

// renameInDir renames the file at path to name, in the same directory,
// replacing a file already called name.
//
// It calls NtSetInformationFile, not SetFileInformationByHandle: kernel32
// resolves a bare name against the process's current directory, and fails
// with ERROR_NOT_SAME_DEVICE when that is on another drive. The native call
// takes a name with no separator and no root directory as a rename within
// the file's own directory.
func renameInDir(path, name string) error {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(p, windows.DELETE|windows.SYNCHRONIZE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return err
	}
	defer func() { _ = windows.CloseHandle(h) }()

	n, err := windows.UTF16FromString(name)
	if err != nil {
		return err
	}
	n = n[:len(n)-1] // FileNameLength counts no terminator
	var info fileRenameInfo
	size := int(unsafe.Offsetof(info.FileName)) + 2*len(n)
	if size < int(unsafe.Sizeof(info)) {
		size = int(unsafe.Sizeof(info))
	}
	buf := make([]byte, size)
	ri := (*fileRenameInfo)(unsafe.Pointer(&buf[0]))
	ri.ReplaceIfExists = 1
	ri.FileNameLength = uint32(2 * len(n))
	copy(unsafe.Slice(&ri.FileName[0], len(n)), n)
	var iosb windows.IO_STATUS_BLOCK
	if err := windows.NtSetInformationFile(h, &iosb, &buf[0], uint32(size), windows.FileRenameInformation); err != nil {
		if st, ok := err.(windows.NTStatus); ok {
			return st.Errno()
		}
		return err
	}
	return nil
}
