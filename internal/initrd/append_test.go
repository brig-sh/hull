// Copyright (c) 2023-2026, Nubificus LTD
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package initrd

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/cavaliergopher/cpio"
)

func TestAddFileToInitrdAppendsRecord(t *testing.T) {
	initrdPath := filepath.Join(t.TempDir(), "initrd.cpio")
	const data = "{\"cmd\":[\"/bin/sh\"]}\n"

	if err := AddFileToInitrd(initrdPath, data, "urunit.conf"); err != nil {
		t.Fatal(err)
	}
	if err := AddFileToInitrd(initrdPath, "second", "other"); err != nil {
		t.Fatal(err)
	}

	f, err := os.Open(initrdPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()

	// Each call appends its own archive, so the reader stops at the first
	// trailer and sees the first file only.
	r := cpio.NewReader(f)
	hdr, err := r.Next()
	if err != nil {
		t.Fatal(err)
	}
	// cpio.Writer numbers a record that asks for inode 0, starting at 1.
	if hdr.Name != "urunit.conf" || hdr.Mode != cpio.FileMode(0o100400) || hdr.Uid != 0 ||
		hdr.Guid != 0 || hdr.Inode != 1 || hdr.Size != int64(len(data)) || hdr.ModTime.IsZero() {
		t.Fatalf("unexpected header %+v", hdr)
	}

	content, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != data {
		t.Fatalf("content %q, want %q", content, data)
	}

	if _, err = r.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("got %v, want EOF", err)
	}
}

func TestAddFileToInitrdMissingDir(t *testing.T) {
	initrdPath := filepath.Join(t.TempDir(), "missing", "initrd.cpio")
	if err := AddFileToInitrd(initrdPath, "x", "x"); err == nil {
		t.Fatal("expected an error")
	}
}
