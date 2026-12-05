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
