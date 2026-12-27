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
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/brig-sh/hull/internal/ext4img"
	"github.com/brig-sh/hull/pkg/store"
	v1 "github.com/google/go-containerregistry/pkg/v1"
)

// LowerRootfsName is the read-only ext4 image of an image's rootfs, kept in
// the image's directory in the store. An overlay-block run boots it as the
// lower disk.
const LowerRootfsName = store.LowerRootfsName

// errSkipLower is the outcome of a pull that does not build the lower.
var errSkipLower = errors.New("not built during the pull")

// buildsLowerAtPull reports whether a pull writes the lower image. It does on
// macOS, the one platform whose runs boot it, unless HULL_PULL_LOWER=0.
func buildsLowerAtPull() bool {
	return runtime.GOOS == "darwin" && os.Getenv("HULL_PULL_LOWER") != "0"
}

// bootFiles are the image files hull reads on the host before a container
// starts: the user's ids and the hosts file. urunc.json is listed to find the
// images that have one, which keep their tree.
var bootFiles = []string{"etc/passwd", "etc/group", "etc/hosts", uruncConfigFile}

const uruncConfigFile = "urunc.json"

// lowerOnlyPull reports whether a pull can leave the unpacked tree out. It can
// when HULL_ROOTFS_MODE=overlay-block says the image is for a run that boots
// the ext4 image. An image labelled for urunc boots a kernel or an initrd out
// of its own tree, so it keeps the tree.
func lowerOnlyPull(labels map[string]string) bool {
	if !buildsLowerAtPull() || os.Getenv("HULL_ROOTFS_MODE") != "overlay-block" {
		return false
	}
	for k := range labels {
		if strings.HasPrefix(k, "com.urunc.") {
			return false
		}
	}
	return true
}

// errNeedsRootfs is an image whose boot files could not be saved on their own.
var errNeedsRootfs = errors.New("the image needs its unpacked tree")

// buildLowerOnly writes the ext4 image and the boot files into the staging
// directory dir, which is then an image without a rootfs/. On errNeedsRootfs
// the ext4 image is good and the caller unpacks the tree beside it.
func buildLowerOnly(layers []v1.Layer, dir string) error {
	info, err := buildLower(layers, filepath.Join(dir, LowerRootfsName), bootFiles)
	if err != nil {
		return err
	}
	// A symlink is resolved inside the tree, with checks, by the readers of
	// the tree. Copying what it points at here would need the same again.
	if len(info.NotCaptured) > 0 {
		return fmt.Errorf("%w: %s is not a plain file", errNeedsRootfs, strings.Join(info.NotCaptured, ", "))
	}
	if _, ok := info.Captured[uruncConfigFile]; ok {
		return fmt.Errorf("%w: it has a %s", errNeedsRootfs, uruncConfigFile)
	}
	return store.WriteBootFiles(dir, info.Captured)
}

// buildLower writes the read-only ext4 image of the layers to path, and
// returns what it holds, with the contents of the files capture names.
//
// The image comes straight from the layer tars, through ext4img: ownership,
// modes and xattrs are the ones the tars carry, so nothing depends on what
// the host file system could hold. The layers are bottom first. The file is
// made read-only once written, as every VMM attaches it read-only.
func buildLower(layers []v1.Layer, path string, capture []string) (ext4img.LowerInfo, error) {
	openers := make([]ext4img.Layer, len(layers))
	for i, l := range layers {
		l := l
		openers[i] = func() (io.ReadCloser, error) { return uncompressedLayer(l) }
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return ext4img.LowerInfo{}, err
	}
	start := time.Now()
	info, err := ext4img.BuildLower(f, openers, ext4img.LowerOptions{Capture: capture})
	// The file can be the only copy of the tree, so its contents are on disk
	// before the pull publishes it.
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(path)
		return info, fmt.Errorf("failed to build %s: %w", LowerRootfsName, err)
	}
	if err := os.Chmod(path, 0o400); err != nil {
		_ = os.Remove(path)
		return info, err
	}
	log.Debugf("built %s: %d entries, %d bytes, in %s", LowerRootfsName, info.Entries, info.ImageSize,
		time.Since(start).Round(time.Millisecond))
	return info, nil
}
