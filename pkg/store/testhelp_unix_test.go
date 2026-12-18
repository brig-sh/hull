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

//go:build !windows

package store

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// tryStoreLock takes the store's lock without waiting and releases it, and
// reports why it could not.
func tryStoreLock(s *Store) error {
	f, err := os.OpenFile(filepath.Join(s.RootDir(), ".lock"), os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return err
	}
	return syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}

// skipWithoutModeBits skips a test that needs chmod 0 to deny access.
func skipWithoutModeBits(*testing.T) {}

// makeRootFixture puts a root filesystem into a staging directory the way
// a pull does: an unpacked rootfs/ directory here, a rootfs.ext4 on
// Windows.
func makeRootFixture(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "rootfs"), 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
}
