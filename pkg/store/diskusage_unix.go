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

//go:build unix

package store

import (
	"io/fs"
	"path/filepath"
	"syscall"
)

// DirDiskUsage sums what a directory tree actually occupies, so the figure
// printed is the space the host gets back rather than the size of the layers
// the image was pulled from.
//
// Blocks, not sizes: an unpacked rootfs is mostly small files, each rounded up
// to a block, and a sparse file occupies less than it claims. Hard links are
// counted once -- unpack creates them for repeated layer entries, and counting
// each name would overstate the total.
//
// APFS clones are counted in full, since each clone reports the blocks it
// shares. Nothing hull writes under images/ is a clone of another entry there,
// so the figure is exact for a store hull built and an upper bound for one
// somebody has copied inside with `cp -c`.
//
// Returns what it managed to measure. A walk that fails part-way gives a low
// figure in a report; refusing to delete over it would be worse.
func DirDiskUsage(dir string) int64 {
	var total int64
	seen := make(map[uint64]bool)
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return nil
		}
		if st.Nlink > 1 {
			if seen[st.Ino] {
				return nil
			}
			seen[st.Ino] = true
		}
		total += st.Blocks * 512
		return nil
	})
	return total
}
