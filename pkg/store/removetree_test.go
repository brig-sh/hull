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

package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// readOnlyImage makes an image whose rootfs holds a directory its owner
// cannot write, with an entry in it, as Fedora's /usr/bin is.
func readOnlyImage(t *testing.T, s *Store, digest string) {
	t.Helper()
	bin := filepath.Join(s.ImageDir(digest), "rootfs", "usr", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "ls"), []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.ImageDir(digest), "image.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(bin, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = filepath.Walk(s.RootDir(), func(p string, fi os.FileInfo, _ error) error {
			if fi != nil && fi.IsDir() {
				_ = os.Chmod(p, 0o755)
			}
			return nil
		})
	})
}

func TestDeleteImageRemovesReadOnlyDirectories(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	digest := "sha256:" + strings.Repeat("a", 64)
	readOnlyImage(t, s, digest)
	if err := s.DeleteImage(digest); err != nil {
		t.Fatalf("DeleteImage: %v", err)
	}
	left, err := os.ReadDir(filepath.Join(s.RootDir(), "images"))
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Errorf("images/ still holds %v after DeleteImage", left)
	}
}

func TestSweepRemovesReadOnlyLeftovers(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	digest := "sha256:" + strings.Repeat("c", 64)
	readOnlyImage(t, s, digest)
	leftover := filepath.Join(s.RootDir(), "images", digest+".tmp-99999")
	if err := os.Rename(s.ImageDir(digest), leftover); err != nil {
		t.Fatal(err)
	}
	removed, err := s.SweepStaging()
	if err != nil {
		t.Fatalf("SweepStaging: %v", err)
	}
	if len(removed) != 1 {
		t.Errorf("SweepStaging removed %v, want the one leftover", removed)
	}
}

// DeleteInstance must remove a bundle that holds a clone of an image rootfs,
// read-only directories included, as an APFS clone made with cp -a does.
func TestDeleteInstanceRemovesReadOnlyDirectories(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir, err := s.CreateInstance("inst")
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "bundle", "rootfs", "usr", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "ls"), []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(bin, 0o555); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteInstance("inst"); err != nil {
		t.Fatalf("DeleteInstance: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("%s survived DeleteInstance (stat: %v)", dir, err)
	}
}

// RemoveTree must never walk through a symlink: a bundle's rootfs can be a
// link to the image, and opening up its directories would change the image.
func TestRemoveTreeDoesNotFollowASymlink(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	base := t.TempDir()
	target := filepath.Join(base, "image", "usr", "bin")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(target, 0o755) })
	parent := filepath.Join(base, "bundle")
	if err := os.Mkdir(parent, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(parent, "rootfs")
	if err := os.Symlink(filepath.Join(base, "image"), link); err != nil {
		t.Fatal(err)
	}
	// A read-only parent makes the first removal fail with a permission error.
	if err := os.Chmod(parent, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o755) })
	_ = RemoveTree(link)
	fi, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0o555 {
		t.Errorf("RemoveTree changed the mode of a directory behind a symlink to %o", got)
	}
}

// An image can link out of its rootfs, as usr/lib -> /some/dir does. Removing
// it must open up only its own read-only directories, never the ones a link
// in it points at.
func TestDeleteImageLeavesALinkedDirectoryAlone(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside")
	inner := filepath.Join(outside, "ro")
	if err := os.MkdirAll(inner, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{inner, outside} {
		if err := os.Chmod(dir, 0o555); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_ = os.Chmod(outside, 0o755)
		_ = os.Chmod(inner, 0o755)
	})
	digest := "sha256:" + strings.Repeat("d", 64)
	readOnlyImage(t, s, digest)
	// A read-only usr keeps the link in place past the first os.RemoveAll,
	// so the removal has to open usr up with the link still in it.
	usr := filepath.Join(s.ImageDir(digest), "rootfs", "usr")
	if err := os.Symlink(outside, filepath.Join(usr, "lib")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(usr, 0o555); err != nil {
		t.Fatal(err)
	}

	if err := s.DeleteImage(digest); err != nil {
		t.Fatalf("DeleteImage: %v", err)
	}
	if _, err := os.Lstat(s.ImageDir(digest)); !os.IsNotExist(err) {
		t.Errorf("image survived DeleteImage (lstat: %v)", err)
	}
	for _, dir := range []string{outside, inner} {
		fi, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("%s behind the link: %v", dir, err)
		}
		if got := fi.Mode().Perm(); got != 0o555 {
			t.Errorf("DeleteImage changed the mode of %s behind a link to %o", dir, got)
		}
	}
}
