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

// linkBundleRootfs fails on Windows. The unix bundle's rootfs is a symlink
// to the image's unpacked tree, and a Windows image has no unpacked tree:
// its root filesystem is to be an ext4 image, which is not ported yet.
func (c *Client) linkBundleRootfs(string, string) error {
	return errMaterializeNotPorted
}
