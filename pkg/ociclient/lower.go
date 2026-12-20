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
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"time"

	"github.com/brig-sh/hull/internal/ext4img"
	v1 "github.com/google/go-containerregistry/pkg/v1"
)

// LowerRootfsName is the read-only ext4 image of an image's rootfs, kept in
// the image's directory in the store. An overlay-block run boots it as the
// lower disk.
const LowerRootfsName = "rootfs.ext4"

// errSkipLower is the outcome of a pull that does not build the lower.
var errSkipLower = errors.New("not built during the pull")

// buildsLowerAtPull reports whether a pull writes the lower image. It does on
// macOS, the one platform whose runs boot it, unless HULL_PULL_LOWER=0.
func buildsLowerAtPull() bool {
	return runtime.GOOS == "darwin" && os.Getenv("HULL_PULL_LOWER") != "0"
}

// buildLower writes the read-only ext4 image of the layers to path.
//
// The image comes straight from the layer tars, through ext4img: ownership,
// modes and xattrs are the ones the tars carry, so nothing depends on what
// the host file system could hold. The layers are bottom first. The file is
// made read-only once written, as every VMM attaches it read-only.
func buildLower(layers []v1.Layer, path string) error {
	openers := make([]ext4img.Layer, len(layers))
	for i, l := range layers {
		l := l
		openers[i] = func() (io.ReadCloser, error) { return uncompressedLayer(l) }
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	start := time.Now()
	info, err := ext4img.BuildLower(f, openers, ext4img.LowerOptions{})
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("failed to build %s: %w", LowerRootfsName, err)
	}
	if err := os.Chmod(path, 0o400); err != nil {
		_ = os.Remove(path)
		return err
	}
	log.Debugf("built %s: %d entries, %d bytes, in %s", LowerRootfsName, info.Entries, info.ImageSize,
		time.Since(start).Round(time.Millisecond))
	return nil
}
