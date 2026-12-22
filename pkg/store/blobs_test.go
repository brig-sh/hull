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
	"testing"
	"time"
)

func writeOldBlob(t *testing.T, s *Store, hex string, data string) string {
	t.Helper()
	if err := os.MkdirAll(s.BlobDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.BlobDir(), hex)
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	then := time.Now().Add(-2 * blobGrace)
	if err := os.Chtimes(path, then, then); err != nil {
		t.Fatal(err)
	}
	return path
}

// A blob reused after UnusedBlobs listed it is kept by DeleteBlob.
func TestDeleteBlobKeepsABlobReusedAfterTheListing(t *testing.T) {
	s := newTestStore(t)
	hex := strings.Repeat("a", 64)
	path := writeOldBlob(t, s, hex, "layer")

	listed, err := s.UnusedBlobs(nil)
	if err != nil || len(listed) != 1 {
		t.Fatalf("UnusedBlobs = %v, %v; want the one blob", listed, err)
	}
	if have, err := s.ReuseBlob(hex, 5); !have || err != nil {
		t.Fatalf("ReuseBlob = %v, %v; want true, nil", have, err)
	}
	if err := s.DeleteBlob(listed[0].Name); !errors.Is(err, ErrBlobInUse) {
		t.Fatalf("DeleteBlob = %v, want ErrBlobInUse", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("the reused blob is gone: %v", err)
	}
}

// Once DeleteBlob has removed a blob, ReuseBlob reports it missing, so the
// pull downloads it again.
func TestReuseBlobAfterDeleteReportsMissing(t *testing.T) {
	s := newTestStore(t)
	hex := strings.Repeat("b", 64)
	writeOldBlob(t, s, hex, "layer")

	if err := s.DeleteBlob(hex); err != nil {
		t.Fatalf("DeleteBlob: %v", err)
	}
	if have, err := s.ReuseBlob(hex, 5); have || err != nil {
		t.Fatalf("ReuseBlob = %v, %v; want false, nil", have, err)
	}
}

// A file of another size is not the layer, and is neither reused nor touched.
func TestReuseBlobRefusesAnotherSize(t *testing.T) {
	s := newTestStore(t)
	hex := strings.Repeat("c", 64)
	path := writeOldBlob(t, s, hex, "short")

	if have, err := s.ReuseBlob(hex, 99); have || err != nil {
		t.Fatalf("ReuseBlob = %v, %v; want false, nil", have, err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.ModTime().After(time.Now().Add(-blobGrace)) {
		t.Error("ReuseBlob touched a file it did not reuse")
	}
	if _, err := s.ReuseBlob("../x", 5); err == nil {
		t.Error("ReuseBlob accepted a name that is not a digest")
	}
}
