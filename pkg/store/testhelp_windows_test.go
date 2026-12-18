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
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// tryStoreLock takes the store's lock without waiting and releases it, and
// reports why it could not.
func tryStoreLock(s *Store) error {
	f, err := os.OpenFile(filepath.Join(s.RootDir(), ".lock"), os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	h := windows.Handle(f.Fd())
	var ol windows.Overlapped
	if err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &ol); err != nil {
		return err
	}
	var ul windows.Overlapped
	return windows.UnlockFileEx(h, 0, 1, 0, &ul)
}

// skipWithoutModeBits skips a test that needs chmod 0 to deny access to
// its owner. Windows has no mode bits: os.Chmod only toggles the read-only
// attribute, which does not stop a read. Access denial is covered by
// TestRestrictedPrincipalIsDenied, which uses the DACL.
func skipWithoutModeBits(t *testing.T) {
	t.Helper()
	t.Skip("Windows has no mode bits; chmod 0 does not deny reads (see TestRestrictedPrincipalIsDenied)")
}

// makeRootFixture puts a root filesystem into a staging directory the way
// a pull does: an unpacked rootfs/ directory on unix, a rootfs.ext4 here.
func makeRootFixture(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	writeTestLower(t, dir, 4096, true)
}
