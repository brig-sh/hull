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
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// publishLowerOnly lays out an image that has an ext4 image and boot files
// but no rootfs/.
func publishLowerOnly(t *testing.T, s *Store) string {
	t.Helper()
	imageDir := saveTestImage(t, s, "example.com/img:tag")
	if err := os.WriteFile(filepath.Join(imageDir, LowerRootfsName), []byte("ext4 image"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteBootFiles(imageDir, map[string][]byte{"etc/passwd": []byte("root:x:0:0::/root:/bin/sh\n")}); err != nil {
		t.Fatal(err)
	}
	if err := WriteUnpackSchema(imageDir); err != nil {
		t.Fatal(err)
	}
	return imageDir
}

func TestImageWithoutARootfsIsComplete(t *testing.T) {
	s := newTestStore(t)
	imageDir := publishLowerOnly(t, s)

	if !s.ImageComplete(testDigest) {
		t.Error("an image with its ext4 image and boot files is not complete")
	}
	if err := s.VerifyImage(testDigest); err != nil {
		t.Errorf("VerifyImage: %v", err)
	}
	if err := s.RefreshImage(testDigest, &ImageMetadata{Ref: "example.com/img:tag", Digest: testDigest}); err != nil {
		t.Errorf("RefreshImage: %v", err)
	}
	if s.HasRootfs(testDigest) {
		t.Error("HasRootfs is true with no rootfs/")
	}
	if got, want := s.ImageFilesDir(testDigest), filepath.Join(imageDir, BootFilesDir); got != want {
		t.Errorf("ImageFilesDir = %s, want %s", got, want)
	}

	// Once the tree is there, it is what everything reads.
	if err := os.Mkdir(s.ImageRootfsDir(testDigest), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := s.ImageFilesDir(testDigest); got != s.ImageRootfsDir(testDigest) {
		t.Errorf("ImageFilesDir = %s with a rootfs/ there", got)
	}
}

// With no tree to fall back on, a missing or truncated ext4 image has to be a
// cache miss, and one a pull repairs.
func TestImageWithoutARootfsNeedsItsExt4Image(t *testing.T) {
	for name, damage := range map[string]func(dir string) error{
		"no ext4 image":  func(dir string) error { return os.Remove(filepath.Join(dir, LowerRootfsName)) },
		"truncated":      func(dir string) error { return os.Truncate(filepath.Join(dir, LowerRootfsName), 3) },
		"no boot files":  func(dir string) error { return os.RemoveAll(filepath.Join(dir, BootFilesDir)) },
		"no size record": func(dir string) error { return os.Remove(filepath.Join(dir, lowerSizeFile)) },
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestStore(t)
			if err := damage(publishLowerOnly(t, s)); err != nil {
				t.Fatal(err)
			}
			if s.ImageComplete(testDigest) {
				t.Error("the image still counts as complete")
			}
			if err := s.VerifyImage(testDigest); !errors.Is(err, ErrImageDamaged) {
				t.Errorf("VerifyImage = %v, want ErrImageDamaged", err)
			}
			err := s.RefreshImage(testDigest, &ImageMetadata{Digest: testDigest})
			if !errors.Is(err, ErrImageNotFound) {
				t.Errorf("RefreshImage = %v, want ErrImageNotFound", err)
			}
		})
	}
}

func TestWriteBootFilesStaysInTheImage(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, LowerRootfsName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteBootFiles(dir, map[string][]byte{"../outside": nil}); err == nil {
		t.Error("a path that leaves the image was accepted")
	}
}
