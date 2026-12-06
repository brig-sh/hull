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
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Another process re-saving a complete image's metadata must never let a
// reader see it missing or half-written. Two Store values on one directory
// stand in for two hull processes.
func TestSaveImageNeverExposesPartialMetadata(t *testing.T) {
	root := t.TempDir()
	writer, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	digest := "sha256:" + strings.Repeat("b", 64)
	if _, err := writer.SaveImage(digest, &ImageMetadata{Ref: "r/x:v1", Digest: digest}); err != nil {
		t.Fatal(err)
	}
	var stop atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; !stop.Load(); i++ {
			ref := "registry.example/a:v1"
			if i%2 == 0 {
				ref = "registry.example/a-much-longer-repository-name/with/path:v1"
			}
			if _, err := writer.SaveImage(digest, &ImageMetadata{Ref: ref, Digest: digest}); err != nil {
				t.Errorf("SaveImage: %v", err)
				return
			}
		}
	}()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if _, err := reader.GetImage(digest); err != nil {
			stop.Store(true)
			<-done
			t.Fatalf("GetImage during a concurrent SaveImage: %v", err)
		}
	}
	stop.Store(true)
	<-done
}

// RefreshImage must not bring back an image another process removed: an
// empty images/<digest> holding only image.json makes a concurrent commit of
// the same digest fail with "file exists".
func TestRefreshImageDoesNotRecreateARemovedImage(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	digest := "sha256:" + strings.Repeat("d", 64)
	err = s.RefreshImage(digest, &ImageMetadata{Ref: "r/x:v1", Digest: digest})
	if !errors.Is(err, ErrImageNotFound) {
		t.Fatalf("RefreshImage of a missing image: %v, want ErrImageNotFound", err)
	}
	if _, err := os.Stat(s.ImageDir(digest)); !os.IsNotExist(err) {
		t.Errorf("RefreshImage created %s (stat: %v)", s.ImageDir(digest), err)
	}
}

// A directory holding only image.json, as an older hull's SaveImage left when
// it raced an rmi, is not an image to refresh.
func TestRefreshImageRefusesADirectoryWithNoRootfs(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	digest := "sha256:" + strings.Repeat("e", 64)
	meta := &ImageMetadata{Ref: "r/x:v1", Digest: digest}
	if _, err := s.SaveImage(digest, meta); err != nil {
		t.Fatal(err)
	}
	if err := s.RefreshImage(digest, meta); !errors.Is(err, ErrImageNotFound) {
		t.Errorf("RefreshImage of a directory with no rootfs: %v, want ErrImageNotFound", err)
	}
	if err := os.Mkdir(filepath.Join(s.ImageDir(digest), "rootfs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := s.RefreshImage(digest, meta); err != nil {
		t.Errorf("RefreshImage with a rootfs: %v", err)
	}
}
