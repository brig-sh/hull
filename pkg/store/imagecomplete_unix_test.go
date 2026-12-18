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
	"testing"
)

// An interrupted pull can leave image.json behind with no rootfs. Callers that
// trusted the metadata alone resolved the image as cached and then failed on
// every run with "failed to copy rootfs", recoverable only by deleting the
// whole store by hand. ImageComplete is what stops that.
func TestImageComplete(t *testing.T) {
	tests := []struct {
		name     string
		metadata bool
		rootfs   bool
		want     bool
	}{
		{"metadata and rootfs", true, true, true},
		{"metadata without rootfs", true, false, false},
		{"rootfs without metadata", false, true, false},
		{"neither", false, false, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestStore(t)
			imageDir := s.ImageDir(testDigest)

			if tt.metadata {
				saveTestImage(t, s, "example.com/img:tag")
			} else if err := os.MkdirAll(imageDir, 0700); err != nil {
				t.Fatalf("MkdirAll: %v", err)
			}
			if tt.rootfs {
				if err := os.MkdirAll(filepath.Join(imageDir, "rootfs"), 0755); err != nil {
					t.Fatalf("MkdirAll rootfs: %v", err)
				}
				if err := WriteUnpackSchema(imageDir); err != nil {
					t.Fatalf("WriteUnpackSchema: %v", err)
				}
			}

			if got := s.ImageComplete(testDigest); got != tt.want {
				t.Errorf("ImageComplete = %v, want %v", got, tt.want)
			}
		})
	}
}

// The exact reproduction of the reported bug: a good image whose rootfs is
// removed (as an interrupt during the pre-rename RemoveAll used to do) must
// stop counting as cached, so the next run re-pulls instead of failing forever.
func TestImageCompleteAfterRootfsLoss(t *testing.T) {
	s := newTestStore(t)
	imageDir := saveTestImage(t, s, "example.com/img:tag")
	if err := os.MkdirAll(filepath.Join(imageDir, "rootfs"), 0755); err != nil {
		t.Fatalf("MkdirAll rootfs: %v", err)
	}
	if err := WriteUnpackSchema(imageDir); err != nil {
		t.Fatalf("WriteUnpackSchema: %v", err)
	}
	if !s.ImageComplete(testDigest) {
		t.Fatal("freshly pulled image should be complete")
	}

	if err := os.RemoveAll(filepath.Join(imageDir, "rootfs")); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}

	if s.ImageComplete(testDigest) {
		t.Error("image with no rootfs must not count as complete")
	}
	// The metadata is deliberately still readable; it is ImageComplete, not
	// GetImage, that callers must consult.
	if _, err := s.GetImage(testDigest); err != nil {
		t.Errorf("GetImage should still succeed: %v", err)
	}
}

// A rootfs that is a file rather than a directory is corruption, not a cache
// hit.
func TestImageCompleteRejectsRootfsFile(t *testing.T) {
	s := newTestStore(t)
	imageDir := saveTestImage(t, s, "example.com/img:tag")
	if err := os.WriteFile(filepath.Join(imageDir, "rootfs"), []byte("not a dir"), 0600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	if s.ImageComplete(testDigest) {
		t.Error("a rootfs file must not count as complete")
	}
}

// The reported bug, reduced. A user's store held a rootfs unpacked before hull
// recorded ownership: usr/bin/sudo was a plain 0755 file owned by the host
// user, with no guest-attr record anywhere in the tree. Nothing about that
// directory looks wrong -- image.json is there, rootfs is a populated
// directory -- so every later run served it happily and sudo never worked.
// A complete-looking image from an older layout must be a cache miss.
func TestOlderLayoutIsNotAcachehit(t *testing.T) {
	s := newTestStore(t)
	imageDir := saveTestImage(t, s, "example.com/img:tag")
	if err := os.MkdirAll(filepath.Join(imageDir, "rootfs", "usr", "bin"), 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	// Exactly what the stale store contained: present, readable, and wrong.
	if err := os.WriteFile(filepath.Join(imageDir, "rootfs", "usr", "bin", "sudo"), []byte("x"), 0755); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	if got := ReadUnpackSchema(imageDir); got != 1 {
		t.Errorf("an unstamped image should read as schema 1, got %d", got)
	}
	if s.ImageComplete(testDigest) {
		t.Fatal("a rootfs unpacked by an older hull must not count as cached: " +
			"it is missing the ownership records and setuid bits the guest needs")
	}

	// And once it has been rewritten by a current unpack, it is a hit again.
	if err := WriteUnpackSchema(imageDir); err != nil {
		t.Fatalf("WriteUnpackSchema: %v", err)
	}
	if !s.ImageComplete(testDigest) {
		t.Error("an image stamped with the current schema should be cached")
	}
}

// A stamp that is not the current version -- from a future hull, or damaged --
// is not a hit either. Only an exact match is.
func TestOnlyTheCurrentSchemaIsAHit(t *testing.T) {
	for _, stamp := range []string{"1", "0", "99", "", "garbage", "2 3"} {
		t.Run("stamp="+stamp, func(t *testing.T) {
			s := newTestStore(t)
			imageDir := saveTestImage(t, s, "example.com/img:tag")
			if err := os.MkdirAll(filepath.Join(imageDir, "rootfs"), 0755); err != nil {
				t.Fatalf("MkdirAll: %v", err)
			}
			if err := os.WriteFile(filepath.Join(imageDir, unpackSchemaFile), []byte(stamp), 0600); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			if s.ImageComplete(testDigest) {
				t.Errorf("schema stamp %q must not count as the current layout %d", stamp, UnpackSchema)
			}
		})
	}
}
