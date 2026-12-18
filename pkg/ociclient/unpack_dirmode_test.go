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
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	v1 "github.com/google/go-containerregistry/pkg/v1"
)

// A directory only has to be widened for as long as the removal takes, and the
// widening must not outlive it.
//
// removeForReplace used to relax the parent by 0300 and leave it that way. That
// is invisible whenever a later layer re-states the directory, because
// applyDirModes then puts the image's mode back -- but an image is free to ship
// a 0500 directory in its base layer, replace one file inside it in a later
// layer, and never mention the directory again. Nothing corrects it then, and
// the rootfs the guest boots has a 0700 directory the image never asked for.
// vz reports the host's mode straight through to the guest, so this is a
// permission change the workload can observe.
func TestRemoveForReplaceRestoresTheParentMode(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode fs.FileMode
	}{
		// Every mode here must be missing 0300, or removeForReplace returns
		// before it ever widens anything and the case proves nothing. That is
		// what the sticky and setgid rows used to do: 0777 and 0750 both
		// already contain 0300, so the first Remove succeeded, the restore
		// path was never entered, and dropping setuid/setgid/sticky from the
		// mask the restore uses -- the reason this test exists -- passed the
		// whole package.
		{"read-only directory", 0o500},
		{"sticky read-only directory", 0o500 | fs.ModeSticky},
		{"setgid read-only directory", 0o500 | fs.ModeSetgid},
		{"setuid read-only directory", 0o500 | fs.ModeSetuid},
		// Write without search, and neither: owner write alone leaves the
		// entries of these unreachable, so the relaxing has to add search
		// as well.
		{"writable directory without search", 0o644},
		{"read-only directory without search", 0o444},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			dir := filepath.Join(base, "d")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "f"), []byte("old"), 0o444); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(dir, tc.mode); err != nil {
				t.Fatal(err)
			}

			root, err := os.OpenRoot(base)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = root.Close() }()

			relaxTreeForCleanup(t, base)
			if err := removeForReplace(root, filepath.Join("d", "f")); err != nil {
				t.Fatalf("removeForReplace: %v", err)
			}

			fi, err := os.Stat(dir)
			if err != nil {
				t.Fatal(err)
			}
			got := fi.Mode() & (fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky)
			if got != tc.mode {
				t.Errorf("parent is %v after the replace, want %v: the widening leaked "+
					"into the rootfs the guest boots", got, tc.mode)
			}

			// Looked up only now: a parent without search hides the entry
			// from the check as well.
			if err := os.Chmod(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(filepath.Join(dir, "f")); !os.IsNotExist(err) {
				t.Fatalf("the entry was not removed: %v", err)
			}
		})
	}
}

// The retried create can succeed and the restore still fail. The caller only
// looks at the error, so a file handed back next to one is never closed, and a
// file that was created is reported as one that was not.
func TestOpenInWritableDirClosesTheFileWhenTheRestoreFails(t *testing.T) {
	base := t.TempDir()
	relaxTreeForCleanup(t, base)
	dir := filepath.Join(base, "d")
	if err := os.Mkdir(dir, 0o555); err != nil {
		t.Fatal(err)
	}

	root, err := os.OpenRoot(base)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()

	var opened *os.File
	file, err := openInWritableDir(root, "d", func() (*os.File, error) {
		f, cErr := root.Create(filepath.Join("d", "f"))
		if cErr != nil {
			return nil, cErr
		}
		opened = f
		// Gone by the time the mode goes back on, so the restore fails.
		if rErr := os.Rename(dir, filepath.Join(base, "moved")); rErr != nil {
			t.Fatal(rErr)
		}
		return f, nil
	})
	if opened == nil {
		t.Fatalf("the retried create never ran: %v", err)
	}
	if !errors.Is(err, errDirModeRestore) {
		t.Fatalf("err = %v, want the restore failure", err)
	}
	if file != nil {
		t.Errorf("got a file back next to the error")
	}
	if _, sErr := opened.Stat(); !errors.Is(sErr, os.ErrClosed) {
		t.Errorf("the created file was left open: Stat = %v", sErr)
		_ = opened.Close()
	}
}

// relaxTreeForCleanup lets t.TempDir remove trees containing read-only dirs.
func relaxTreeForCleanup(t *testing.T, dir string) {
	t.Helper()
	t.Cleanup(func() {
		_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err == nil && d.Type().IsDir() {
				_ = os.Chmod(p, 0o755)
			}
			return nil
		})
	})
}

func readOnlyBaseLayer(t *testing.T, dirMode int64) v1.Layer {
	t.Helper()
	return &staticLayer{data: rawTarball(t,
		tarEntry{hdr: tar.Header{Name: "testbin/", Typeflag: tar.TypeDir, Mode: dirMode}},
		tarEntry{hdr: tar.Header{Name: "testbin/target", Typeflag: tar.TypeReg, Mode: 0o644}, body: "hello\n"},
		tarEntry{hdr: tar.Header{Name: "testbin/oldlink", Typeflag: tar.TypeSymlink, Linkname: "target", Mode: 0o777}},
		tarEntry{hdr: tar.Header{Name: "testbin/nested/", Typeflag: tar.TypeDir, Mode: 0o555}},
		tarEntry{hdr: tar.Header{Name: "testbin/nested/inner", Typeflag: tar.TypeReg, Mode: 0o444}, body: "inner\n"},
		tarEntry{hdr: tar.Header{Name: "alias", Typeflag: tar.TypeSymlink, Linkname: "testbin", Mode: 0o777}},
	).Bytes()}
}

func assertModeBits(t *testing.T, path string, want fs.FileMode) {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat(%s): %v", path, err)
	}
	got := fi.Mode() & (fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky)
	if got != want {
		t.Errorf("%s mode = %v, want %v", path, got, want)
	}
}

// A directory can lack owner search as well as write: COPY --chmod=644 on a
// directory produces one. Rewriting and adding files inside it from a later
// layer worked while the relaxing added 0300, and has to keep working, with
// the image's mode back on the directory afterwards.
func TestUnpackLayersIntoDirectoryWithoutSearch(t *testing.T) {
	for _, mode := range []int64{0o644, 0o600, 0o444} {
		t.Run(fs.FileMode(mode).String(), func(t *testing.T) {
			rootfs := filepath.Join(t.TempDir(), "rootfs")
			relaxTreeForCleanup(t, rootfs)

			layers := []v1.Layer{
				&staticLayer{data: rawTarball(t,
					tarEntry{hdr: tar.Header{Name: "app/", Typeflag: tar.TypeDir, Mode: mode}},
					tarEntry{hdr: tar.Header{Name: "app/old", Typeflag: tar.TypeReg, Mode: 0o644}, body: "old\n"},
				).Bytes()},
				&staticLayer{data: rawTarball(t,
					tarEntry{hdr: tar.Header{Name: "app/old", Typeflag: tar.TypeReg, Mode: 0o644}, body: "rewritten\n"},
					tarEntry{hdr: tar.Header{Name: "app/new", Typeflag: tar.TypeReg, Mode: 0o644}, body: "new\n"},
				).Bytes()},
			}
			if err := UnpackLayers(layers, rootfs, nil); err != nil {
				t.Fatalf("UnpackLayers: %v", err)
			}

			app := filepath.Join(rootfs, "app")
			assertModeBits(t, app, fs.FileMode(mode))
			if err := os.Chmod(app, 0o755); err != nil {
				t.Fatal(err)
			}
			for name, want := range map[string]string{"old": "rewritten\n", "new": "new\n"} {
				if got, err := os.ReadFile(filepath.Join(app, name)); err != nil || string(got) != want {
					t.Errorf("app/%s = %q, %v; want %q", name, got, err, want)
				}
			}
		})
	}
}

// A later layer may mutate inside a 0555/01555 directory without re-stating the
// directory itself; every mutating unpack path must succeed and restore the
// parent's full mode bits afterwards.
func TestUnpackLayersIntoReadOnlyDirectory(t *testing.T) {
	const (
		parentTarMode  int64       = 0o1555
		parentWantMode fs.FileMode = 0o555 | fs.ModeSticky
	)

	cases := []struct {
		name    string
		entries []tarEntry
		check   func(t *testing.T, rootfs string)
	}{
		{
			name: "regular file",
			entries: []tarEntry{
				{hdr: tar.Header{Name: "testbin/added", Typeflag: tar.TypeReg, Mode: 0o644}, body: "added\n"},
			},
			check: func(t *testing.T, rootfs string) {
				if got, err := os.ReadFile(filepath.Join(rootfs, "testbin/added")); err != nil || string(got) != "added\n" {
					t.Errorf("testbin/added = %q, %v", got, err)
				}
			},
		},
		{
			name: "symlink create and replace",
			entries: []tarEntry{
				{hdr: tar.Header{Name: "testbin/link", Typeflag: tar.TypeSymlink, Linkname: "target", Mode: 0o777}},
				{hdr: tar.Header{Name: "testbin/oldlink", Typeflag: tar.TypeSymlink, Linkname: "link", Mode: 0o777}},
			},
			check: func(t *testing.T, rootfs string) {
				if got, err := os.Readlink(filepath.Join(rootfs, "testbin/link")); err != nil || got != "target" {
					t.Errorf("testbin/link -> %q, %v", got, err)
				}
				if got, err := os.Readlink(filepath.Join(rootfs, "testbin/oldlink")); err != nil || got != "link" {
					t.Errorf("testbin/oldlink -> %q, %v", got, err)
				}
			},
		},
		{
			name: "hardlink",
			entries: []tarEntry{
				{hdr: tar.Header{Name: "testbin/hard", Typeflag: tar.TypeLink, Linkname: "testbin/target", Mode: 0o644}},
			},
			check: func(t *testing.T, rootfs string) {
				src, err := os.Lstat(filepath.Join(rootfs, "testbin/target"))
				if err != nil {
					t.Fatal(err)
				}
				dst, err := os.Lstat(filepath.Join(rootfs, "testbin/hard"))
				if err != nil {
					t.Fatal(err)
				}
				if !os.SameFile(src, dst) {
					t.Errorf("testbin/hard does not share an inode with testbin/target")
				}
			},
		},
		{
			name: "subdir and nested read-only ancestors",
			entries: []tarEntry{
				{hdr: tar.Header{Name: "testbin/sub/", Typeflag: tar.TypeDir, Mode: 0o755}},
				{hdr: tar.Header{Name: "testbin/deep/a/b/file", Typeflag: tar.TypeReg, Mode: 0o644}, body: "deep\n"},
				{hdr: tar.Header{Name: "testbin/nested/sub/file", Typeflag: tar.TypeReg, Mode: 0o644}, body: "nested\n"},
			},
			check: func(t *testing.T, rootfs string) {
				assertModeBits(t, filepath.Join(rootfs, "testbin/sub"), 0o755)
				if got, err := os.ReadFile(filepath.Join(rootfs, "testbin/deep/a/b/file")); err != nil || string(got) != "deep\n" {
					t.Errorf("testbin/deep/a/b/file = %q, %v", got, err)
				}
				if got, err := os.ReadFile(filepath.Join(rootfs, "testbin/nested/sub/file")); err != nil || string(got) != "nested\n" {
					t.Errorf("testbin/nested/sub/file = %q, %v", got, err)
				}
				assertModeBits(t, filepath.Join(rootfs, "testbin/nested"), 0o555)
			},
		},
		{
			name: "through contained symlink",
			entries: []tarEntry{
				{hdr: tar.Header{Name: "alias/via_link", Typeflag: tar.TypeSymlink, Linkname: "target", Mode: 0o777}},
			},
			check: func(t *testing.T, rootfs string) {
				if got, err := os.Readlink(filepath.Join(rootfs, "testbin/via_link")); err != nil || got != "target" {
					t.Errorf("testbin/via_link -> %q, %v", got, err)
				}
			},
		},
		{
			name: "whiteout of file and nested read-only dir",
			entries: []tarEntry{
				{hdr: tar.Header{Name: "testbin/.wh.target", Typeflag: tar.TypeReg, Mode: 0o644}},
				{hdr: tar.Header{Name: "testbin/.wh.nested", Typeflag: tar.TypeReg, Mode: 0o644}},
			},
			check: func(t *testing.T, rootfs string) {
				for _, gone := range []string{"testbin/target", "testbin/nested"} {
					if _, err := os.Lstat(filepath.Join(rootfs, gone)); !os.IsNotExist(err) {
						t.Errorf("%s should have been removed by whiteout, err=%v", gone, err)
					}
				}
			},
		},
		{
			name: "opaque whiteout",
			entries: []tarEntry{
				{hdr: tar.Header{Name: "testbin/.wh..wh..opq", Typeflag: tar.TypeReg, Mode: 0o644}},
				{hdr: tar.Header{Name: "testbin/fresh", Typeflag: tar.TypeReg, Mode: 0o644}, body: "fresh\n"},
			},
			check: func(t *testing.T, rootfs string) {
				for _, gone := range []string{"testbin/target", "testbin/oldlink", "testbin/nested"} {
					if _, err := os.Lstat(filepath.Join(rootfs, gone)); !os.IsNotExist(err) {
						t.Errorf("%s should have been removed by opaque whiteout, err=%v", gone, err)
					}
				}
				if got, err := os.ReadFile(filepath.Join(rootfs, "testbin/fresh")); err != nil || string(got) != "fresh\n" {
					t.Errorf("testbin/fresh = %q, %v", got, err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rootfs := filepath.Join(t.TempDir(), "rootfs")
			relaxTreeForCleanup(t, rootfs)

			layers := []v1.Layer{
				readOnlyBaseLayer(t, parentTarMode),
				&staticLayer{data: rawTarball(t, tc.entries...).Bytes()},
			}
			if err := UnpackLayers(layers, rootfs, nil); err != nil {
				t.Fatalf("UnpackLayers: %v", err)
			}
			tc.check(t, rootfs)
			assertModeBits(t, filepath.Join(rootfs, "testbin"), parentWantMode)
		})
	}
}

func TestWhiteoutInReadOnlyDirDoesNotFollowSymlinkOutsideRootfs(t *testing.T) {
	rootfs, outside := escapeSetup(t)
	relaxTreeForCleanup(t, rootfs)
	relaxTreeForCleanup(t, outside)

	victim := filepath.Join(outside, "keep")
	if err := os.WriteFile(victim, []byte("keep"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(outside, 0o555); err != nil {
		t.Fatal(err)
	}

	layers := []v1.Layer{
		&staticLayer{data: rawTarball(t,
			tarEntry{hdr: tar.Header{Name: "testbin/", Typeflag: tar.TypeDir, Mode: 0o555}},
			tarEntry{hdr: tar.Header{Name: "testbin/escape", Typeflag: tar.TypeSymlink, Linkname: outside, Mode: 0o777}},
		).Bytes()},
		&staticLayer{data: rawTarball(t,
			tarEntry{hdr: tar.Header{Name: "testbin/.wh.escape", Typeflag: tar.TypeReg, Mode: 0o644}},
		).Bytes()},
	}

	if err := UnpackLayers(layers, rootfs, nil); err != nil {
		t.Fatalf("UnpackLayers: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(rootfs, "testbin/escape")); !os.IsNotExist(err) {
		t.Errorf("testbin/escape should have been unlinked, err=%v", err)
	}
	if _, err := os.Stat(victim); err != nil {
		t.Errorf("host file outside rootfs was affected: %v", err)
	}
	assertModeBits(t, outside, 0o555)
	assertModeBits(t, filepath.Join(rootfs, "testbin"), 0o555)
}
