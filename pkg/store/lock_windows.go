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

	"golang.org/x/sys/windows"
)

// fileAddFile is FILE_ADD_FILE (FILE_WRITE_DATA for a file): the access that
// makes a second open conflict with the share mode of the first.
const fileAddFile = 0x2

// lockPoll is how often a waiting directory lock retries.
const lockPoll = 25 * time.Millisecond

// lockDir takes the lock on dir, waiting for it or not. Busy without waiting
// is ErrStagingInUse.
//
// There is no flock on Windows, and LockFileEx locks byte ranges of files,
// not directories. The lock here is the directory handle itself: it is
// opened for read and for adding files, with a share mode of read and
// delete but not write. A second open that asks for the same access is
// refused with a sharing violation for as long as the first handle lives,
// which is what a held lock is. The handle dies with the process, so the
// lock does too, and FILE_SHARE_DELETE leaves the directory renamable
// and removable while the lock is held, which the commit and the sweeper
// both rely on. Handles that ask only for attributes (os.Stat, SameFile)
// are not subject to the share mode.
//
// The waiting form polls: there is no blocking wait on a sharing violation.
func lockDir(dir string, wait bool) (*StagingLock, error) {
	name, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return nil, err
	}
	for {
		h, err := windows.CreateFile(name,
			windows.GENERIC_READ|fileAddFile,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_DELETE,
			nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
		if err == nil {
			return &StagingLock{f: os.NewFile(uintptr(h), dir)}, nil
		}
		if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			return nil, &os.PathError{Op: "open", Path: dir, Err: err}
		}
		if !wait {
			return nil, fmt.Errorf("%w: %s", ErrStagingInUse, filepath.Base(dir))
		}
		time.Sleep(lockPoll)
	}
}

// Close releases the lock. Closing twice is harmless.
func (l *StagingLock) Close() error {
	if l == nil || l.f == nil {
		return nil
	}
	f := l.f
	l.f = nil
	return f.Close()
}

// lockFile takes an exclusive lock on the store, serializing mutations
// across processes (the in-process mutex only covers one process). It is
// LockFileEx on the first byte of <root>\.lock, blocking, and it is
// released by the unlock function or when the handle closes. It returns
// the unlock function.
func (s *Store) lockFile() (func(), error) {
	lockPath := filepath.Join(s.rootDir, ".lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("failed to open store lock: %w", err)
	}
	h := windows.Handle(f.Fd())
	var ol windows.Overlapped
	if err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &ol); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("failed to lock store: %w", err)
	}
	return func() {
		var ol windows.Overlapped
		_ = windows.UnlockFileEx(h, 0, 1, 0, &ol)
		_ = f.Close()
	}, nil
}
