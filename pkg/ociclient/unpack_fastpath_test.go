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

package ociclient

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/partial"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/klauspost/compress/gzip"
	"github.com/klauspost/compress/zstd"
)

// The extractor remembers the directories a layer has created. A directory
// that a later entry of the same layer replaces with a symlink out of the
// rootfs must not be taken as still there: the file under it is refused, and
// nothing lands outside.
func TestExtractTarRefusesAFileUnderADirectoryReplacedMidLayer(t *testing.T) {
	for _, kind := range []string{"absolute", "relative"} {
		t.Run(kind, func(t *testing.T) {
			rootfs, outside := escapeSetup(t)
			layer := rawTarball(t,
				tarEntry{hdr: tar.Header{Name: "a/", Typeflag: tar.TypeDir, Mode: 0o755}},
				tarEntry{hdr: tar.Header{Name: "a/first", Typeflag: tar.TypeReg, Mode: 0o644}, body: "1"},
				tarEntry{hdr: tar.Header{Name: "a", Typeflag: tar.TypeSymlink, Linkname: symlinkEscapes(outside)[kind], Mode: 0o777}},
				tarEntry{hdr: tar.Header{Name: "a/pwned", Typeflag: tar.TypeReg, Mode: 0o644}, body: "owned"},
			)
			err := extractTarIgnoreChown(layer, rootfs)
			if err == nil || !strings.Contains(err.Error(), "a/pwned") {
				t.Errorf("extraction = %v, want a refusal naming a/pwned", err)
			}
			if _, serr := os.Lstat(filepath.Join(outside, "pwned")); !os.IsNotExist(serr) {
				t.Errorf("a file was created outside the rootfs: %v", serr)
			}
		})
	}
}

// A directory replaced by a symlink inside the rootfs is followed, as
// MkdirAll would follow it: the file lands in the link's target.
func TestExtractTarFollowsADirectoryReplacedByAnInnerSymlinkMidLayer(t *testing.T) {
	rootfs := t.TempDir()
	layer := rawTarball(t,
		tarEntry{hdr: tar.Header{Name: "usr/lib/", Typeflag: tar.TypeDir, Mode: 0o755}},
		tarEntry{hdr: tar.Header{Name: "lib/", Typeflag: tar.TypeDir, Mode: 0o755}},
		tarEntry{hdr: tar.Header{Name: "lib/one", Typeflag: tar.TypeReg, Mode: 0o644}, body: "1"},
		tarEntry{hdr: tar.Header{Name: "lib", Typeflag: tar.TypeSymlink, Linkname: "usr/lib", Mode: 0o777}},
		tarEntry{hdr: tar.Header{Name: "lib/two", Typeflag: tar.TypeReg, Mode: 0o644}, body: "2"},
	)
	if err := extractTarIgnoreChown(layer, rootfs); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(rootfs, "usr/lib/two")); err != nil || string(got) != "2" {
		t.Errorf("usr/lib/two = %q (%v), want the file written through the link", got, err)
	}
}

// The exclusive create fails on a file the same layer already wrote, here
// read-only, and the entry takes the replace path.
func TestExtractTarReplacesAReadOnlyFileWithinOneLayer(t *testing.T) {
	rootfs := t.TempDir()
	layer := rawTarball(t,
		tarEntry{hdr: tar.Header{Name: "etc/f", Typeflag: tar.TypeReg, Mode: 0o444}, body: "old"},
		tarEntry{hdr: tar.Header{Name: "etc/f", Typeflag: tar.TypeReg, Mode: 0o444}, body: "new"},
	)
	if err := extractTarIgnoreChown(layer, rootfs); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(rootfs, "etc/f")); err != nil || string(got) != "new" {
		t.Errorf("etc/f = %q (%v), want %q", got, err, "new")
	}
}

type bytesCompressed struct{ data []byte }

func (b *bytesCompressed) Digest() (v1.Hash, error) {
	return v1.Hash{Algorithm: "sha256", Hex: "00"}, nil
}
func (b *bytesCompressed) Size() (int64, error)                { return int64(len(b.data)), nil }
func (b *bytesCompressed) MediaType() (types.MediaType, error) { return types.DockerLayer, nil }
func (b *bytesCompressed) Compressed() (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(b.data)), nil
}

// The layer's compression is told from its bytes, whatever its media type
// says, for each kind an image can carry.
func TestUncompressedLayerReadsEachCompression(t *testing.T) {
	plain := tarball(t, [][2]string{{"hello", "world"}}).Bytes()
	var gz, zs bytes.Buffer
	gw := gzip.NewWriter(&gz)
	_, _ = gw.Write(plain)
	_ = gw.Close()
	zw, err := zstd.NewWriter(&zs)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = zw.Write(plain)
	_ = zw.Close()

	for name, data := range map[string][]byte{"uncompressed": plain, "gzip": gz.Bytes(), "zstd": zs.Bytes()} {
		t.Run(name, func(t *testing.T) {
			l, err := partial.CompressedToLayer(&bytesCompressed{data: data})
			if err != nil {
				t.Fatal(err)
			}
			rc, err := uncompressedLayer(l)
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(rc)
			_ = rc.Close()
			if err != nil || !bytes.Equal(got, plain) {
				t.Errorf("read %d bytes (%v), want the %d-byte tar", len(got), err, len(plain))
			}
		})
	}
}

// A whiteout that deletes a directory the same layer created leaves the
// remembered directory gone. The next file under it has to create it again.
func TestExtractTarRecreatesADirectoryAWhiteoutRemovedMidLayer(t *testing.T) {
	rootfs := t.TempDir()
	layer := rawTarball(t,
		tarEntry{hdr: tar.Header{Name: "opt/app/", Typeflag: tar.TypeDir, Mode: 0o755}},
		tarEntry{hdr: tar.Header{Name: "opt/app/old", Typeflag: tar.TypeReg, Mode: 0o644}, body: "old"},
		tarEntry{hdr: tar.Header{Name: "opt/.wh.app", Typeflag: tar.TypeReg, Mode: 0o644}},
		tarEntry{hdr: tar.Header{Name: "opt/app/new", Typeflag: tar.TypeReg, Mode: 0o644}, body: "new"},
	)
	if err := extractTarIgnoreChown(layer, rootfs); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(rootfs, "opt/app/new")); err != nil || string(got) != "new" {
		t.Errorf("opt/app/new = %q (%v), want %q", got, err, "new")
	}
	if _, err := os.Lstat(filepath.Join(rootfs, "opt/app/old")); !os.IsNotExist(err) {
		t.Errorf("the whiteout did not remove opt/app/old: %v", err)
	}
}
