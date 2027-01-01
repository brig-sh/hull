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
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// An image is stored in one of two forms. The first has the unpacked tree in
// rootfs/, with or without the ext4 image built from it. The second has only
// the ext4 image, and boot-files/ with the few files hull reads on the host
// before a guest starts. The second form is what an overlay-block run needs,
// and takes half the space. rootfs/ can be added to it later from the layers
// in the blob directory, which makes it the first form.

const (
	// LowerRootfsName is the read-only ext4 image of an image's rootfs, kept
	// in the image's directory.
	LowerRootfsName = "rootfs.ext4"
	// BootFilesDir is a tree with the image files hull reads on the host.
	BootFilesDir = "boot-files"
	// lowerSizeFile holds the size the ext4 image was published with.
	lowerSizeFile = "rootfs-ext4-size"
)

// WriteBootFiles makes the staging directory imageDir an image without a
// rootfs/. files maps paths in the image to their contents. The ext4 image
// must be there already, since its size is recorded to tell a truncated one
// later.
func WriteBootFiles(imageDir string, files map[string][]byte) error {
	fi, err := os.Stat(filepath.Join(imageDir, LowerRootfsName))
	if err != nil {
		return fmt.Errorf("failed to inspect the ext4 image: %w", err)
	}
	dir := filepath.Join(imageDir, BootFilesDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("failed to create %s: %w", BootFilesDir, err)
	}
	for name, data := range files {
		if !filepath.IsLocal(name) {
			return fmt.Errorf("not a path inside the image: %q", name)
		}
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return fmt.Errorf("failed to save %s: %w", name, err)
		}
		if err := os.WriteFile(p, data, 0o600); err != nil {
			return fmt.Errorf("failed to save %s: %w", name, err)
		}
	}
	size := strconv.FormatInt(fi.Size(), 10) + "\n"
	if err := os.WriteFile(filepath.Join(imageDir, lowerSizeFile), []byte(size), 0o600); err != nil {
		return fmt.Errorf("failed to record the ext4 image size: %w", err)
	}
	return nil
}

// isDir reports whether path is a directory. A path that is not there is not
// one; any other failure to look is an error.
func isDir(path string) (bool, error) {
	fi, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return fi.IsDir(), nil
}

// lowerOnlyDamage says what is wrong with an image that has no rootfs/, or
// nil when an overlay-block run can boot it.
func lowerOnlyDamage(imageDir string) error {
	ok, err := isDir(filepath.Join(imageDir, BootFilesDir))
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("it has no rootfs")
	}
	data, err := os.ReadFile(filepath.Join(imageDir, lowerSizeFile))
	if err != nil {
		return err
	}
	want, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return fmt.Errorf("the recorded ext4 image size %q is not a size", strings.TrimSpace(string(data)))
	}
	fi, err := os.Stat(filepath.Join(imageDir, LowerRootfsName))
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() || fi.Size() != want {
		return fmt.Errorf("%s holds %d bytes, %d were recorded when it was pulled", LowerRootfsName, fi.Size(), want)
	}
	return nil
}

// hasImageTree reports whether imageDir holds an image in either form.
func hasImageTree(imageDir string) (bool, error) {
	ok, err := isDir(filepath.Join(imageDir, "rootfs"))
	if ok || err != nil {
		return ok, err
	}
	return lowerOnlyDamage(imageDir) == nil, nil
}

// HasRootfs reports whether the image has its unpacked tree. A complete image
// without one can only boot from its ext4 image.
func (s *Store) HasRootfs(digest string) bool {
	ok, err := isDir(s.ImageRootfsDir(digest))
	return ok && err == nil
}

// ImageFilesDir returns the directory hull reads the image's own files from:
// rootfs/, or boot-files/ in an image without one.
func (s *Store) ImageFilesDir(digest string) string {
	if !s.HasRootfs(digest) {
		dir := filepath.Join(s.ImageDir(digest), BootFilesDir)
		if ok, err := isDir(dir); ok && err == nil {
			return dir
		}
	}
	return s.ImageRootfsDir(digest)
}
