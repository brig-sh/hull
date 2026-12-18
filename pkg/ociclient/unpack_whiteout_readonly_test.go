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

package ociclient

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	gcrtarball "github.com/google/go-containerregistry/pkg/v1/tarball"
)

func headerLayer(t *testing.T, hs ...*tar.Header) v1.Layer {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, h := range hs {
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	b := buf.Bytes()
	l, err := gcrtarball.LayerFromOpener(func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(b)), nil })
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func openUp(t *testing.T, dir string) {
	t.Cleanup(func() {
		_ = filepath.Walk(dir, func(p string, fi os.FileInfo, _ error) error {
			if fi != nil && fi.IsDir() {
				_ = os.Chmod(p, 0o755)
			}
			return nil
		})
	})
}

// A lower layer makes usr/bin read-only, as Fedora's is; an upper layer
// deletes a file in it, or a whole read-only tree, or empties it.
func TestWhiteoutUnderReadOnlyDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	lower := func() v1.Layer {
		return headerLayer(t,
			&tar.Header{Name: "usr/", Typeflag: tar.TypeDir, Mode: 0o755},
			&tar.Header{Name: "usr/bin/", Typeflag: tar.TypeDir, Mode: 0o555},
			&tar.Header{Name: "usr/bin/old", Typeflag: tar.TypeReg, Mode: 0o755},
			&tar.Header{Name: "usr/bin/keep", Typeflag: tar.TypeReg, Mode: 0o755},
			&tar.Header{Name: "usr/bin/sub/", Typeflag: tar.TypeDir, Mode: 0o555},
			&tar.Header{Name: "usr/bin/sub/f", Typeflag: tar.TypeReg, Mode: 0o644},
		)
	}
	for _, tc := range []struct {
		name    string
		upper   *tar.Header
		gone    []string
		present []string
	}{
		{"file", &tar.Header{Name: "usr/bin/.wh.old", Typeflag: tar.TypeReg}, []string{"usr/bin/old"}, []string{"usr/bin/keep", "usr/bin/sub/f"}},
		{"read-only tree", &tar.Header{Name: "usr/bin/.wh.sub", Typeflag: tar.TypeReg}, []string{"usr/bin/sub"}, []string{"usr/bin/old", "usr/bin/keep"}},
		{"opaque", &tar.Header{Name: "usr/bin/.wh..wh..opq", Typeflag: tar.TypeReg}, []string{"usr/bin/old", "usr/bin/keep", "usr/bin/sub"}, []string{"usr/bin"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "rootfs")
			openUp(t, dir)
			if err := UnpackLayers([]v1.Layer{lower(), headerLayer(t, tc.upper)}, dir, newProgress(true, 2, 0)); err != nil {
				t.Fatalf("UnpackLayers: %v", err)
			}
			for _, p := range tc.gone {
				if _, err := os.Lstat(filepath.Join(dir, p)); !os.IsNotExist(err) {
					t.Errorf("%s survived its whiteout (lstat: %v)", p, err)
				}
			}
			for _, p := range tc.present {
				if _, err := os.Lstat(filepath.Join(dir, p)); err != nil {
					t.Errorf("%s is gone: %v", p, err)
				}
			}
			fi, err := os.Stat(filepath.Join(dir, "usr/bin"))
			if err != nil {
				t.Fatal(err)
			}
			if got := fi.Mode().Perm(); got != 0o555 {
				t.Errorf("usr/bin mode is %o after the whiteout, want 555", got)
			}
		})
	}
}

// A whiteout of a symlink in a read-only directory removes the link and
// leaves what it points at, modes included, as it was.
func TestWhiteoutOfASymlinkUnderReadOnlyDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	lower := headerLayer(t,
		&tar.Header{Name: "usr/", Typeflag: tar.TypeDir, Mode: 0o755},
		&tar.Header{Name: "usr/libexec/", Typeflag: tar.TypeDir, Mode: 0o755},
		&tar.Header{Name: "usr/libexec/x11/", Typeflag: tar.TypeDir, Mode: 0o2555},
		&tar.Header{Name: "usr/libexec/x11/f", Typeflag: tar.TypeReg, Mode: 0o644},
		&tar.Header{Name: "usr/bin/", Typeflag: tar.TypeDir, Mode: 0o555},
		&tar.Header{Name: "usr/bin/x11", Typeflag: tar.TypeSymlink, Linkname: "../libexec/x11"},
	)
	upper := headerLayer(t, &tar.Header{Name: "usr/bin/.wh.x11", Typeflag: tar.TypeReg})
	dir := filepath.Join(t.TempDir(), "rootfs")
	openUp(t, dir)
	if err := UnpackLayers([]v1.Layer{lower, upper}, dir, newProgress(true, 2, 0)); err != nil {
		t.Fatalf("UnpackLayers: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "usr/bin/x11")); !os.IsNotExist(err) {
		t.Errorf("usr/bin/x11 survived its whiteout (lstat: %v)", err)
	}
	fi, err := os.Stat(filepath.Join(dir, "usr/libexec/x11"))
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode() & (os.ModePerm | os.ModeSetgid); got != 0o555|os.ModeSetgid {
		t.Errorf("the whiteout of a link changed the mode of what it points at to %v", got)
	}
}

// An upper layer can replace a file in a read-only directory with a symlink
// or a hard link.
func TestLinkReplacesAFileUnderReadOnlyDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	lower := func() v1.Layer {
		return headerLayer(t,
			&tar.Header{Name: "usr/", Typeflag: tar.TypeDir, Mode: 0o755},
			&tar.Header{Name: "usr/bin/", Typeflag: tar.TypeDir, Mode: 0o555},
			&tar.Header{Name: "usr/bin/bash", Typeflag: tar.TypeReg, Mode: 0o755},
			&tar.Header{Name: "usr/bin/sh", Typeflag: tar.TypeReg, Mode: 0o755},
		)
	}
	for _, tc := range []struct {
		name  string
		upper *tar.Header
		check func(t *testing.T, dir string, fi os.FileInfo) bool
	}{
		{"symlink", &tar.Header{Name: "usr/bin/sh", Typeflag: tar.TypeSymlink, Linkname: "bash"},
			func(_ *testing.T, _ string, fi os.FileInfo) bool { return fi.Mode()&os.ModeSymlink != 0 }},
		// The lower layer's sh is already a regular file, so only sharing
		// bash's inode shows the link was made.
		{"hard link", &tar.Header{Name: "usr/bin/sh", Typeflag: tar.TypeLink, Linkname: "usr/bin/bash"},
			func(t *testing.T, dir string, fi os.FileInfo) bool {
				bash, err := os.Lstat(filepath.Join(dir, "usr/bin/bash"))
				if err != nil {
					t.Fatal(err)
				}
				return fi.Mode().IsRegular() && os.SameFile(fi, bash)
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "rootfs")
			openUp(t, dir)
			if err := UnpackLayers([]v1.Layer{lower(), headerLayer(t, tc.upper)}, dir, newProgress(true, 2, 0)); err != nil {
				t.Fatalf("UnpackLayers: %v", err)
			}
			fi, err := os.Lstat(filepath.Join(dir, "usr/bin/sh"))
			if err != nil {
				t.Fatal(err)
			}
			if !tc.check(t, dir, fi) {
				t.Errorf("usr/bin/sh is %v after the upper layer replaced it", fi.Mode())
			}
			bin, err := os.Stat(filepath.Join(dir, "usr/bin"))
			if err != nil {
				t.Fatal(err)
			}
			if got := bin.Mode().Perm(); got != 0o555 {
				t.Errorf("usr/bin mode is %o afterwards, want 555", got)
			}
		})
	}
}

// An upper layer can empty a read-only directory with an opaque whiteout and
// fill it again in the same layer: the whiteout and every entry after it
// need the directory writable.
func TestOpaqueWhiteoutRepopulatesReadOnlyDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	lower := headerLayer(t,
		&tar.Header{Name: "usr/", Typeflag: tar.TypeDir, Mode: 0o755},
		&tar.Header{Name: "usr/bin/", Typeflag: tar.TypeDir, Mode: 0o555},
		&tar.Header{Name: "usr/bin/old", Typeflag: tar.TypeReg, Mode: 0o755},
	)
	upper := headerLayer(t,
		&tar.Header{Name: "usr/bin/.wh..wh..opq", Typeflag: tar.TypeReg},
		&tar.Header{Name: "usr/bin/sub/", Typeflag: tar.TypeDir, Mode: 0o755},
		&tar.Header{Name: "usr/bin/new", Typeflag: tar.TypeReg, Mode: 0o755},
	)
	dir := filepath.Join(t.TempDir(), "rootfs")
	openUp(t, dir)
	if err := UnpackLayers([]v1.Layer{lower, upper}, dir, newProgress(true, 2, 0)); err != nil {
		t.Fatalf("UnpackLayers: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "usr/bin/old")); !os.IsNotExist(err) {
		t.Errorf("usr/bin/old survived the opaque whiteout (lstat: %v)", err)
	}
	for _, p := range []string{"usr/bin/sub", "usr/bin/new"} {
		if _, err := os.Lstat(filepath.Join(dir, p)); err != nil {
			t.Errorf("%s from the upper layer is missing: %v", p, err)
		}
	}
	bin, err := os.Stat(filepath.Join(dir, "usr/bin"))
	if err != nil {
		t.Fatal(err)
	}
	if got := bin.Mode().Perm(); got != 0o555 {
		t.Errorf("usr/bin mode is %o afterwards, want 555", got)
	}
}
