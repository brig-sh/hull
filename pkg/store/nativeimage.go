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
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// A native image is one built for the host's own OS, which a process
// instance on Windows runs on the host: its layers are unpacked as they are
// into rootfs\ (NativeRootfsDir), and nativeRecordFile records how many
// entries the tree had when it was published.

// NativeRootfsDir is the directory a native image is unpacked into.
const NativeRootfsDir = "rootfs"

// nativeRecordFile holds the entry count of a native image's tree.
const nativeRecordFile = "rootfs-native"

// WriteNativeRecord records that imageDir holds a native image of entries
// entries. Call it on the staging directory, before the rename that
// publishes it.
func WriteNativeRecord(imageDir string, entries int) error {
	if err := os.WriteFile(filepath.Join(imageDir, nativeRecordFile), []byte(strconv.Itoa(entries)+"\n"), 0o600); err != nil {
		return fmt.Errorf("failed to record the image tree: %w", err)
	}
	return nil
}

// readNativeRecord returns the entry count WriteNativeRecord wrote, and
// whether imageDir is a native image at all.
func readNativeRecord(imageDir string) (entries int, native bool, err error) {
	data, err := os.ReadFile(filepath.Join(imageDir, nativeRecordFile))
	if os.IsNotExist(err) {
		return 0, false, nil
	}
	if err != nil {
		return 0, true, err
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || n < 0 {
		return 0, true, fmt.Errorf("the recorded image tree %q is not a count", strings.TrimSpace(string(data)))
	}
	return n, true, nil
}

// IsNativeImage reports whether imageDir holds a native image.
func IsNativeImage(imageDir string) bool {
	_, native, _ := readNativeRecord(imageDir)
	return native
}

// CountTree counts every entry below dir, dir itself left out. A directory
// that cannot be read counts as one entry and its contents as none.
func CountTree(dir string) (int, error) {
	n := -1
	err := filepath.WalkDir(dir, func(p string, _ fs.DirEntry, err error) error {
		if err != nil && p == dir {
			return err
		}
		n++
		if err != nil {
			return fs.SkipDir
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}
