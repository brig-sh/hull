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

package store

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// ImageRootPresent says whether the image's root filesystem is there: the
// unpacked rootfs/ directory.
func ImageRootPresent(imageDir string) bool {
	fi, err := os.Stat(filepath.Join(imageDir, "rootfs"))
	return err == nil && fi.IsDir()
}

// statImageRoot is ImageRootPresent for a caller that has to tell a root
// filesystem that is not there from one that could not be looked at: false
// and no error when it is missing or not a directory, the error otherwise.
func statImageRoot(imageDir string) (bool, error) {
	fi, err := os.Stat(filepath.Join(imageDir, "rootfs"))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return fi.IsDir(), nil
}

// rootfsEntriesFile holds the number of entries under rootfs/ at the moment
// the image was published. It is what lets a later pull tell an image that
// has lost part of its tree since from one that is still what was published.
const rootfsEntriesFile = "rootfs-entries"

// CountRootfsEntries counts every entry under rootfs/ in imageDir, the
// directory itself excluded.
//
// Nothing writes into a published rootfs: `hull run` shares it read-only or
// clones it into the instance, so the count a pull records holds for as long
// as the image does.
//
// A directory that cannot be listed counts as one entry and its contents as
// none. Unpack puts the image's own mode on every directory it ships, and an
// image is free to ship one its owner cannot read; the walk sees the same
// mode when the count is recorded and when it is checked, so the two agree,
// and a pull is not failed over a count. Only a rootfs that is not there at
// all is an error.
func CountRootfsEntries(imageDir string) (int, error) {
	root := filepath.Join(imageDir, "rootfs")
	n := -1 // the root is visited first and does not count
	err := filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			if path == root {
				return err
			}
			// WalkDir has already called back for this directory once,
			// without an error, and it was counted then.
			return fs.SkipDir
		}
		n++
		return nil
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

// WriteRootfsEntries records the rootfs entry count in imageDir. Call it on
// the staging directory, after the last layer is unpacked and before the
// rename that publishes it, so a published image always carries the count it
// was published with.
func WriteRootfsEntries(imageDir string) error {
	n, err := CountRootfsEntries(imageDir)
	if err != nil {
		return fmt.Errorf("failed to count the rootfs entries: %w", err)
	}
	p := filepath.Join(imageDir, rootfsEntriesFile)
	if err := os.WriteFile(p, []byte(strconv.Itoa(n)+"\n"), 0600); err != nil {
		return fmt.Errorf("failed to record the rootfs entry count: %w", err)
	}
	return nil
}

// readRootfsEntries returns the recorded count, and false when the image
// carries none, which is what an image published before the count existed
// looks like.
func readRootfsEntries(imageDir string) (int, bool, error) {
	data, err := os.ReadFile(filepath.Join(imageDir, rootfsEntriesFile))
	if err != nil {
		if os.IsNotExist(err) {
			return 0, false, nil
		}
		return 0, false, err
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || n < 0 {
		return 0, false, fmt.Errorf("the recorded rootfs entry count %q is not a count", strings.TrimSpace(string(data)))
	}
	return n, true, nil
}

// rootfsShort compares the rootfs against its recorded count, and returns
// the ErrImageDamaged error for a shortfall, nil for a tree that is whole or
// unrecorded, and any other error for a record or a tree that could not be
// read.
func (s *Store) rootfsShort(imageDir string) (short error, err error) {
	recorded, ok, err := readRootfsEntries(imageDir)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrImageDamaged, err)
	}
	if !ok {
		return nil, nil
	}
	found, err := CountRootfsEntries(imageDir)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrImageDamaged, err)
	}
	if found < recorded {
		return fmt.Errorf("%w: rootfs holds %d entries, %d were recorded when it was pulled",
			ErrImageDamaged, found, recorded), nil
	}
	return nil, nil
}
