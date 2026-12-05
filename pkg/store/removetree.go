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
	"io/fs"
	"os"
	"path/filepath"
)

// RemoveTree removes path and everything under it, as os.RemoveAll does, even
// when a directory inside it denies its owner write or search permission.
//
// An unpacked rootfs keeps the image's directory modes, and images ship
// read-only directories: Fedora's /usr/bin is 0555. Unlinking an entry needs
// write permission on its directory, even for the owner, so os.RemoveAll run
// by an unprivileged hull fails on such an image and leaves it half-deleted,
// and every later sweep fails on the same directory. When the first attempt
// is refused, this gives the owner full permission on every directory below
// path and tries again.
//
// The walk goes through an os.Root opened on path, and changes only
// directories, never what a symlink points at: an image controls the names
// and links inside its rootfs, and must not be able to aim the chmod at a
// file outside it.
func RemoveTree(path string) error {
	err := os.RemoveAll(path)
	if err == nil || !errors.Is(err, fs.ErrPermission) {
		return err
	}
	// Only a real directory is walked. A symlink, such as a bundle's rootfs
	// link to an image, would have os.OpenRoot open what it points at.
	if fi, lerr := os.Lstat(path); lerr != nil || !fi.IsDir() {
		return err
	}
	// The parent of path must be writable to remove path itself; that is
	// the store's own directory, and not something an image decides.
	root, openErr := os.OpenRoot(path)
	if openErr != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	_ = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, walkErr error) error {
		// WalkDir visits a directory before reading it, so a directory the
		// owner cannot read or search is opened up before the walk descends.
		if walkErr == nil && d.IsDir() {
			_ = root.Chmod(filepath.FromSlash(p), 0o700)
		}
		return nil
	})
	return os.RemoveAll(path)
}
