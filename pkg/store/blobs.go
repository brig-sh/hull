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
	"regexp"
	"sort"
	"strings"
	"time"
)

// blobGrace is how long a blob nothing names is kept. A pull downloads its
// blobs, or touches the ones it reuses, before it writes the image record
// that names them, and reads them again until it does.
const blobGrace = time.Hour

var blobHex = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ErrBlobInUse is returned by DeleteBlob for a blob touched within blobGrace,
// which a pull may be about to read.
var ErrBlobInUse = errors.New("blob was used recently")

// Blob is a file in the store's blob directory.
type Blob struct {
	// Name is the file name: the hex digest of a layer, or a partial
	// download.
	Name  string
	Bytes int64
	// Partial says the file is a download that never finished.
	Partial bool
}

// BlobDir returns the directory that holds the compressed layers.
func (s *Store) BlobDir() string {
	return filepath.Join(s.rootDir, "blobs", "sha256")
}

// UnusedBlobs lists the blobs no image in keep names, and the partial
// downloads, that have not been touched for blobGrace.
//
// keep is the set of layer digests ("sha256:<hex>") of the images that stay.
// A blob is named by digest only after its download was checked, so a file
// whose name is not a digest is a download that stopped.
func (s *Store) UnusedBlobs(keep map[string]bool) ([]Blob, error) {
	entries, err := os.ReadDir(s.BlobDir())
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	cutoff := time.Now().Add(-blobGrace)
	var out []Blob
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() || info.ModTime().After(cutoff) {
			continue
		}
		name := e.Name()
		switch {
		case blobHex.MatchString(name):
			if keep["sha256:"+name] {
				continue
			}
			out = append(out, Blob{Name: name, Bytes: info.Size()})
		case strings.Contains(name, ".tmp-"):
			out = append(out, Blob{Name: name, Bytes: info.Size(), Partial: true})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// ReuseBlob reports whether the blob directory holds a regular file of size
// bytes for the digest hex, and touches it so that prune keeps it. The check
// and the touch hold the store lock, which DeleteBlob also takes, so a blob
// reported here is not deleted by a prune that listed it earlier.
func (s *Store) ReuseBlob(hex string, size int64) (bool, error) {
	if !blobHex.MatchString(hex) {
		return false, fmt.Errorf("not a blob digest: %q", hex)
	}
	unlock, err := s.lockFile()
	if err != nil {
		return false, err
	}
	defer unlock()
	path := filepath.Join(s.BlobDir(), hex)
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() != size {
		return false, nil
	}
	now := time.Now()
	if err := os.Chtimes(path, now, now); err != nil {
		return false, nil
	}
	return true, nil
}

// DeleteBlob removes one file from the blob directory. The name must be a
// plain file name there, as UnusedBlobs returns it.
//
// The age is checked again under the store lock, since a pull may have reused
// the blob after UnusedBlobs listed it. A blob touched within blobGrace is
// kept and ErrBlobInUse is returned.
func (s *Store) DeleteBlob(name string) error {
	if name == "" || name != filepath.Base(name) || strings.HasPrefix(name, ".") {
		return fmt.Errorf("not a blob name: %q", name)
	}
	unlock, err := s.lockFile()
	if err != nil {
		return err
	}
	defer unlock()
	path := filepath.Join(s.BlobDir(), name)
	fi, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if fi.ModTime().After(time.Now().Add(-blobGrace)) {
		return ErrBlobInUse
	}
	err = os.Remove(path)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}
