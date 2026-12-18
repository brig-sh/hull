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

//go:build windows

package store

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// LowerImageName is the image's root filesystem on Windows: one ext4 image
// built from the layers at pull time. Nothing is unpacked onto NTFS.
const LowerImageName = "rootfs.ext4"

// lowerRecordFile holds what the pull knew about the image when it
// published it: its size in bytes and the number of tree entries it
// holds, as "<size> <entries>".
const lowerRecordFile = "rootfs-ext4"

// ext4MagicOffset is where a superblock carries s_magic: 1024 bytes in,
// at offset 56 of the superblock.
const ext4MagicOffset = 1024 + 56

// ImageRootPresent says whether the image's root filesystem is there: a
// regular rootfs.ext4, or for a native image the rootfs\ directory.
func ImageRootPresent(imageDir string) bool {
	ok, err := statImageRoot(imageDir)
	return err == nil && ok
}

// statImageRoot is ImageRootPresent for a caller that has to tell a root
// filesystem that is not there from one that could not be looked at: false
// and no error when it is missing or not a regular file, the error
// otherwise.
func statImageRoot(imageDir string) (bool, error) {
	if IsNativeImage(imageDir) {
		fi, err := os.Stat(filepath.Join(imageDir, NativeRootfsDir))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return false, nil
			}
			return false, err
		}
		return fi.IsDir(), nil
	}
	fi, err := os.Stat(filepath.Join(imageDir, LowerImageName))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return fi.Mode().IsRegular(), nil
}

// WriteLowerRecord records the size of rootfs.ext4 in imageDir and the
// number of entries it was built from. Call it on the staging directory,
// after the image is written and closed and before the rename that
// publishes it, so a published image carries the size it was published
// with. Nothing writes into a published rootfs.ext4: the guest mounts it
// read-only as the lower layer.
func WriteLowerRecord(imageDir string, entries int) error {
	fi, err := os.Stat(filepath.Join(imageDir, LowerImageName))
	if err != nil {
		return fmt.Errorf("failed to size the root filesystem image: %w", err)
	}
	rec := fmt.Sprintf("%d %d\n", fi.Size(), entries)
	if err := os.WriteFile(filepath.Join(imageDir, lowerRecordFile), []byte(rec), 0600); err != nil {
		return fmt.Errorf("failed to record the root filesystem image size: %w", err)
	}
	return nil
}

// readLowerRecord parses the record WriteLowerRecord wrote.
func readLowerRecord(imageDir string) (size int64, entries int, err error) {
	data, err := os.ReadFile(filepath.Join(imageDir, lowerRecordFile))
	if err != nil {
		return 0, 0, err
	}
	f := strings.Fields(string(data))
	if len(f) != 2 {
		return 0, 0, fmt.Errorf("the recorded image size %q is not \"<size> <entries>\"", strings.TrimSpace(string(data)))
	}
	size, err1 := strconv.ParseInt(f[0], 10, 64)
	entries, err2 := strconv.Atoi(f[1])
	if err1 != nil || err2 != nil || size <= 0 || entries < 0 {
		return 0, 0, fmt.Errorf("the recorded image size %q is not a size and a count", strings.TrimSpace(string(data)))
	}
	return size, entries, nil
}

// rootfsShort compares rootfs.ext4 against what the pull recorded. It
// returns the ErrImageDamaged error when the file is not the recorded
// size or does not carry an ext4 superblock, and any other error for a
// record or an image that could not be read.
//
// Unlike a tree of files, the image is one immutable file, so any change
// of size is damage and not only a smaller one. An image with no record
// is damaged as well: every Windows image is published with one.
func (s *Store) rootfsShort(imageDir string) (short error, err error) {
	if IsNativeImage(imageDir) {
		return nativeShort(imageDir)
	}
	want, _, err := readLowerRecord(imageDir)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrImageDamaged, err)
	}
	f, err := os.Open(filepath.Join(imageDir, LowerImageName))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrImageDamaged, err)
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrImageDamaged, err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%w: %s is not a regular file", ErrImageDamaged, LowerImageName), nil
	}
	if fi.Size() != want {
		return fmt.Errorf("%w: %s is %d bytes, %d were recorded when it was pulled",
			ErrImageDamaged, LowerImageName, fi.Size(), want), nil
	}
	var magic [2]byte
	if _, err := f.ReadAt(magic[:], ext4MagicOffset); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return fmt.Errorf("%w: %s is too short to hold a superblock", ErrImageDamaged, LowerImageName), nil
		}
		return nil, fmt.Errorf("%w: %w", ErrImageDamaged, err)
	}
	if binary.LittleEndian.Uint16(magic[:]) != 0xEF53 {
		return fmt.Errorf("%w: %s has no ext4 superblock", ErrImageDamaged, LowerImageName), nil
	}
	return nil, nil
}

// nativeShort compares a native image's tree against its record: fewer
// entries than recorded is damage. It returns ErrImageDamaged for that, and
// any other error for a record or a tree that could not be read.
func nativeShort(imageDir string) (short error, err error) {
	want, _, err := readNativeRecord(imageDir)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrImageDamaged, err)
	}
	got, err := CountTree(filepath.Join(imageDir, NativeRootfsDir))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrImageDamaged, err)
	}
	if got < want {
		return fmt.Errorf("%w: %s holds %d entries, %d were recorded when it was pulled",
			ErrImageDamaged, NativeRootfsDir, got, want), nil
	}
	return nil, nil
}
