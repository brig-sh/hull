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

package ociclient

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/brig-sh/hull/pkg/store"
)

// linkBundleRootfs points the bundle's rootfs at the image's unpacked tree.
func (c *Client) linkBundleRootfs(bundleDir, imageDigest string) error {
	// Create rootfs symlink to the image rootfs
	rootfsLink := filepath.Join(bundleDir, "rootfs")
	// rootfs may be a clone of the image rather than a link to it, with the
	// image's read-only directories.
	if err := store.RemoveTree(rootfsLink); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove existing rootfs symlink: %w", err)
	}

	// Use absolute symlink to the image rootfs directory
	// Use digest as-is since it's stored exactly as returned (with "sha256:" prefix if present)
	absTarget := c.store.ImageRootfsDir(imageDigest)

	if err := os.Symlink(absTarget, rootfsLink); err != nil {
		return fmt.Errorf("failed to create rootfs symlink: %w", err)
	}
	return nil
}

// userLookupDir is the tree a named image USER is resolved against: the
// bundle's rootfs, that is the image's unpacked tree.
func (c *Client) userLookupDir(bundleDir, _ string) string {
	return filepath.Join(bundleDir, "rootfs")
}
