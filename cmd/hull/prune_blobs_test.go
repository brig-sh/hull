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

//go:build darwin

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/brig-sh/hull/pkg/store"
)

// putBlob writes a blob file of the given age into the store.
func putBlob(t *testing.T, s *store.Store, name string, age time.Duration) string {
	t.Helper()
	if err := os.MkdirAll(s.BlobDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.BlobDir(), name)
	if err := os.WriteFile(path, []byte("blob "+name), 0o600); err != nil {
		t.Fatal(err)
	}
	then := time.Now().Add(-age)
	if err := os.Chtimes(path, then, then); err != nil {
		t.Fatal(err)
	}
	return path
}

func hexOf(c byte) string { return strings.Repeat(string(c), 64) }

// A layer the removed image alone used goes with it. A layer the kept image
// also uses stays, as does a blob written in the last hour, which a pull in
// progress may still read. A download that never finished goes.
func TestPruneRemovesTheBlobsNoKeptImageUses(t *testing.T) {
	s := newCacheTestStore(t)
	shared, onlyOld, unnamed, recent := hexOf('a'), hexOf('b'), hexOf('c'), hexOf('d')
	seedMetadata(t, s, &store.ImageMetadata{
		Ref: cacheTestRef, Digest: cacheTestDigest, PulledAt: time.Now().Add(-24 * time.Hour),
		Layers: []string{"sha256:" + shared, "sha256:" + onlyOld},
	}, true)
	seedMetadata(t, s, &store.ImageMetadata{
		Ref: cacheTestRef, Digest: otherTestDigest, Layers: []string{"sha256:" + shared},
	}, true)
	paths := map[string]string{}
	for _, name := range []string{shared, onlyOld, unnamed} {
		paths[name] = putBlob(t, s, name, 2*time.Hour)
	}
	paths[recent] = putBlob(t, s, recent, time.Minute)
	partial := putBlob(t, s, unnamed+".tmp-123-abcdef", 2*time.Hour)

	var out bytes.Buffer
	if err := pruneStoreIn(&out, s, false, false, ""); err != nil {
		t.Fatalf("pruneStoreIn: %v\n%s", err, out.String())
	}
	for name, wantGone := range map[string]bool{shared: false, onlyOld: true, unnamed: true, recent: false} {
		_, err := os.Stat(paths[name])
		if gone := os.IsNotExist(err); gone != wantGone {
			t.Errorf("blob %s…: gone=%v, want %v", name[:4], gone, wantGone)
		}
	}
	if _, err := os.Stat(partial); !os.IsNotExist(err) {
		t.Errorf("the partial download was kept: %v", err)
	}
	if !strings.Contains(out.String(), "layer no image uses") || !strings.Contains(out.String(), "partial layer download") {
		t.Errorf("the output does not say why the blobs went:\n%s", out.String())
	}
}

// A dry run names the blobs and removes nothing.
func TestPruneDryRunKeepsTheBlobs(t *testing.T) {
	s := newCacheTestStore(t)
	path := putBlob(t, s, hexOf('e'), 2*time.Hour)

	var out bytes.Buffer
	if err := pruneStoreIn(&out, s, false, true, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("a dry run removed the blob: %v", err)
	}
	if !strings.Contains(out.String(), "Would remove blobs/sha256/") {
		t.Errorf("the dry run did not name the blob:\n%s", out.String())
	}
}

// DeleteBlob takes a plain file name from the blob directory and nothing that
// would reach outside it.
func TestDeleteBlobRefusesAPath(t *testing.T) {
	s := newCacheTestStore(t)
	for _, name := range []string{"", "../image.json", "a/b", ".hidden"} {
		if err := s.DeleteBlob(name); err == nil {
			t.Errorf("DeleteBlob(%q) was accepted", name)
		}
	}
}

// A pull that reuses a blob after prune listed it keeps it: the delete checks
// the time again under the store lock, and the space is not counted.
func TestPruneKeepsABlobAPullReusedAfterTheListing(t *testing.T) {
	s := newCacheTestStore(t)
	name := hexOf('f')
	path := putBlob(t, s, name, 2*time.Hour)

	targets, err := pruneTargets(s, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 1 || !targets[0].blob {
		t.Fatalf("pruneTargets = %+v, want the one blob", targets)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if have, err := s.ReuseBlob(name, fi.Size()); !have || err != nil {
		t.Fatalf("ReuseBlob = %v, %v; want true, nil", have, err)
	}

	var out bytes.Buffer
	reclaimed, err := removePruneTargets(&out, s, targets, false)
	if err != nil {
		t.Fatalf("removePruneTargets: %v\n%s", err, out.String())
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("the reused blob was removed: %v", err)
	}
	if reclaimed != 0 {
		t.Errorf("reclaimed = %d, want 0", reclaimed)
	}
	if !strings.Contains(out.String(), "Left blobs/sha256/"+name+" alone") {
		t.Errorf("the output does not say the blob was kept:\n%s", out.String())
	}
}
