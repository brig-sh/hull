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
	"testing"
	"time"
)

const testDigest = "sha256:c408baae42f5c74c0661fbc20a289fd23d4322988e52c88cd54108e5c4c74893"

func newTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

func saveTestImage(t *testing.T, s *Store, ref string) string {
	t.Helper()
	dir, err := s.SaveImage(testDigest, &ImageMetadata{
		Ref:      ref,
		Digest:   testDigest,
		PulledAt: time.Now(),
		Size:     42,
	})
	if err != nil {
		t.Fatalf("SaveImage: %v", err)
	}
	return dir
}

func TestSaveAndGetImage(t *testing.T) {
	s := newTestStore(t)
	saveTestImage(t, s, "example.com/img:tag")

	got, err := s.GetImage(testDigest)
	if err != nil {
		t.Fatalf("GetImage: %v", err)
	}
	if got.Ref != "example.com/img:tag" || got.Digest != testDigest || got.Size != 42 {
		t.Fatalf("round-trip mismatch: %+v", got)
	}
}

func TestWriteImageMetadataIsReadableByGetImage(t *testing.T) {
	s := newTestStore(t)
	// Mimic the pull path: metadata written into a staging dir that is then
	// renamed into place, so rootfs and metadata appear together.
	staging := filepath.Join(s.RootDir(), "images", imageDirName(testDigest)+".tmp-1")
	makeRootFixture(t, staging)
	if err := WriteImageMetadata(staging, &ImageMetadata{Ref: "r", Digest: testDigest}); err != nil {
		t.Fatalf("WriteImageMetadata: %v", err)
	}
	if err := WriteUnpackSchema(staging); err != nil {
		t.Fatalf("WriteUnpackSchema: %v", err)
	}
	if err := os.Rename(staging, s.ImageDir(testDigest)); err != nil {
		t.Fatalf("Rename: %v", err)
	}

	if !s.ImageComplete(testDigest) {
		t.Error("image published by rename should be complete")
	}
	got, err := s.GetImage(testDigest)
	if err != nil {
		t.Fatalf("GetImage: %v", err)
	}
	if got.Ref != "r" {
		t.Errorf("Ref = %q, want %q", got.Ref, "r")
	}
}

func TestListImagesIgnoresStagingDirs(t *testing.T) {
	s := newTestStore(t)
	saveTestImage(t, s, "example.com/img:tag")
	// Leftovers from an interrupted pull must not surface as images. They now
	// carry an image.json too, since the pull path stages metadata alongside
	// the rootfs, so the directory name is the only thing telling them apart.
	for _, name := range []string{imageDirName(testDigest) + ".tmp-123", imageDirName(testDigest) + ".old-123"} {
		dir := filepath.Join(s.RootDir(), "images", name)
		if err := os.MkdirAll(filepath.Join(dir, "rootfs"), 0755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if err := WriteImageMetadata(dir, &ImageMetadata{Ref: "staging", Digest: testDigest}); err != nil {
			t.Fatalf("WriteImageMetadata: %v", err)
		}
	}

	images, err := s.ListImages()
	if err != nil {
		t.Fatalf("ListImages: %v", err)
	}
	if len(images) != 1 {
		t.Fatalf("ListImages returned %d images, want 1", len(images))
	}
}

func TestInstanceStateExitStatusRoundTrip(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateInstance("job1"); err != nil {
		t.Fatal(err)
	}
	code := 7
	exited := time.Now().Truncate(time.Second)
	if err := s.SaveInstance(&InstanceState{
		ID: "job1", Status: "stopped", ExitCode: &code, ExitedAt: exited,
	}); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetInstance("job1")
	if err != nil {
		t.Fatal(err)
	}
	if got.ExitCode == nil || *got.ExitCode != 7 {
		t.Errorf("ExitCode = %v, want 7", got.ExitCode)
	}
	if !got.ExitedAt.Equal(exited) {
		t.Errorf("ExitedAt = %v, want %v", got.ExitedAt, exited)
	}

	// A record written without the fields (the pre-shape) must
	// load with a nil code: "ended without a reportable status".
	if err := s.SaveInstance(&InstanceState{ID: "job1", Status: "stopped"}); err != nil {
		t.Fatal(err)
	}
	plain, err := s.GetInstance("job1")
	if err != nil {
		t.Fatal(err)
	}
	if plain.ExitCode != nil {
		t.Errorf("ExitCode = %v, want nil for a record without a status", plain.ExitCode)
	}
}
