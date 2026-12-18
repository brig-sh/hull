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

// writeTestLower writes a rootfs.ext4 of the given size with an ext4 magic
// where a superblock has it, records it, and stamps the schema, the way a
// pull publishes one.
func writeTestLower(t *testing.T, imageDir string, size int, magic bool) {
	t.Helper()
	b := make([]byte, size)
	if magic && size > ext4MagicOffset+1 {
		b[ext4MagicOffset], b[ext4MagicOffset+1] = 0x53, 0xEF
	}
	if err := os.WriteFile(filepath.Join(imageDir, LowerImageName), b, 0600); err != nil {
		t.Fatal(err)
	}
	if err := WriteLowerRecord(imageDir, 7); err != nil {
		t.Fatal(err)
	}
	if err := WriteUnpackSchema(imageDir); err != nil {
		t.Fatal(err)
	}
}

func TestImageCompleteNeedsTheExt4Image(t *testing.T) {
	tests := []struct {
		name     string
		metadata bool
		image    bool
		want     bool
	}{
		{"metadata and image", true, true, true},
		{"metadata without image", true, false, false},
		{"image without metadata", false, true, false},
		{"neither", false, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestStore(t)
			imageDir := s.ImageDir(testDigest)
			if tt.metadata {
				saveTestImage(t, s, "example.com/img:tag")
			} else if err := os.MkdirAll(imageDir, 0700); err != nil {
				t.Fatal(err)
			}
			if tt.image {
				writeTestLower(t, imageDir, 4096, true)
			}
			if got := s.ImageComplete(testDigest); got != tt.want {
				t.Errorf("ImageComplete = %v, want %v", got, tt.want)
			}
		})
	}
}

// A directory called rootfs.ext4 and a stale schema are both a miss.
func TestImageCompleteRejectsADirectoryAndAnOldSchema(t *testing.T) {
	s := newTestStore(t)
	imageDir := saveTestImage(t, s, "example.com/img:tag")
	if err := os.Mkdir(filepath.Join(imageDir, LowerImageName), 0700); err != nil {
		t.Fatal(err)
	}
	if s.ImageComplete(testDigest) {
		t.Error("a directory named rootfs.ext4 counted as complete")
	}
	if err := os.Remove(filepath.Join(imageDir, LowerImageName)); err != nil {
		t.Fatal(err)
	}
	writeTestLower(t, imageDir, 4096, true)
	if err := os.WriteFile(filepath.Join(imageDir, unpackSchemaFile), []byte("2\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if s.ImageComplete(testDigest) {
		t.Error("an image with an older schema counted as complete")
	}
}

func TestVerifyImageComparesTheRecordedSize(t *testing.T) {
	s := newTestStore(t)
	imageDir := saveTestImage(t, s, "example.com/img:tag")
	writeTestLower(t, imageDir, 4096, true)
	if err := s.VerifyImage(testDigest); err != nil {
		t.Fatalf("a whole image failed verification: %v", err)
	}
	// Longer is damage too: the image is one immutable file.
	f, err := os.OpenFile(filepath.Join(imageDir, LowerImageName), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte{0}); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if err := s.VerifyImage(testDigest); !errors.Is(err, ErrImageDamaged) {
		t.Fatalf("VerifyImage on a grown image = %v, want ErrImageDamaged", err)
	}
}

func TestVerifyImageChecksTheSuperblockMagic(t *testing.T) {
	s := newTestStore(t)
	imageDir := saveTestImage(t, s, "example.com/img:tag")
	writeTestLower(t, imageDir, 4096, false)
	if err := s.VerifyImage(testDigest); !errors.Is(err, ErrImageDamaged) {
		t.Fatalf("VerifyImage with no magic = %v, want ErrImageDamaged", err)
	}
	writeTestLower(t, imageDir, 512, false)
	if err := s.VerifyImage(testDigest); !errors.Is(err, ErrImageDamaged) {
		t.Fatalf("VerifyImage of a short file = %v, want ErrImageDamaged", err)
	}
}

func TestVerifyImageRefusesAMissingOrDamagedRecord(t *testing.T) {
	s := newTestStore(t)
	imageDir := saveTestImage(t, s, "example.com/img:tag")
	writeTestLower(t, imageDir, 4096, true)
	rec := filepath.Join(imageDir, lowerRecordFile)
	for _, stamp := range []string{"", "garbage", "-1 3", "4096", "4096 x", "0 0"} {
		if err := os.WriteFile(rec, []byte(stamp), 0600); err != nil {
			t.Fatal(err)
		}
		if err := s.VerifyImage(testDigest); !errors.Is(err, ErrImageDamaged) {
			t.Errorf("record %q: VerifyImage = %v, want ErrImageDamaged", stamp, err)
		}
	}
	if err := os.Remove(rec); err != nil {
		t.Fatal(err)
	}
	if err := s.VerifyImage(testDigest); !errors.Is(err, ErrImageDamaged) {
		t.Errorf("no record: VerifyImage = %v, want ErrImageDamaged", err)
	}
}
