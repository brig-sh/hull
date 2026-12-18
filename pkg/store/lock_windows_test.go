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
	"os"
	"path/filepath"
	"testing"
)

// The store and staging locks are not ported yet, and say so instead of
// handing out a lock that serializes nothing.
func TestWindowsLocksNameThemselves(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const want = "store locking is not ported to Windows yet"
	if _, err := s.lockFile(); err == nil || err.Error() != want {
		t.Fatalf("lockFile error = %v, want %q", err, want)
	}
	dir := filepath.Join(s.RootDir(), "images", "x.tmp-1")
	if _, err := CreateStaging(dir); err == nil || err.Error() != want {
		t.Fatalf("CreateStaging error = %v, want %q", err, want)
	}
	if _, err := lockDir(dir, false); !errors.Is(err, errLockNotPorted) {
		t.Fatalf("lockDir error = %v, want errLockNotPorted", err)
	}
	var l *StagingLock
	if err := l.Close(); err != nil {
		t.Fatalf("nil lock Close = %v", err)
	}
}

func TestWindowsDirDiskUsageSumsSizes(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "a"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a", "f"), make([]byte, 1000), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "g"), make([]byte, 24), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := DirDiskUsage(dir); got != 1024 {
		t.Fatalf("DirDiskUsage = %d, want 1024", got)
	}
}
