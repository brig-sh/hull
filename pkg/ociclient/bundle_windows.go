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

package ociclient

import (
	"fmt"
	"path/filepath"

	"github.com/brig-sh/hull/pkg/store"
)

// linkBundleRootfs links nothing on Windows: the bundle is config.json
// only, and the image's root filesystem is its rootfs.ext4, which the run
// attaches as a disk. It fails for an image that has none.
func (c *Client) linkBundleRootfs(_, imageDigest string) error {
	imageDir := c.store.ImageDir(imageDigest)
	if !store.ImageRootPresent(imageDir) {
		return fmt.Errorf("image %s has no %s in %s", imageDigest, store.LowerImageName, imageDir)
	}
	return nil
}

// userLookupDir is the tree a named image USER is resolved against: the
// etc/passwd and etc/group the pull saved from the image, since there is
// no unpacked tree to read them from.
func (c *Client) userLookupDir(_, imageDigest string) string {
	return GuestFilesPath(c.store, imageDigest)
}

// GuestFilesPath is the directory of the files a pull saved from the image
// beside its rootfs.ext4: etc/passwd, etc/group and etc/hosts, when the
// image has them.
func GuestFilesPath(s *store.Store, imageDigest string) string {
	return filepath.Join(s.ImageDir(imageDigest), guestFilesDir)
}
