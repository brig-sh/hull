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
	"errors"

	v1 "github.com/google/go-containerregistry/pkg/v1"
)

// On Windows the layers are never unpacked onto NTFS: the image root
// filesystem is to be an ext4 image built from the layer tars, booted as a
// virtio-blk disk. That builder is not ported yet, so a pull fails before
// it downloads anything, with an error that says what is missing.
var errMaterializeNotPorted = errors.New("building the image root filesystem is not ported to Windows yet")

// canMaterialize fails with errMaterializeNotPorted; see above.
func canMaterialize() error {
	return errMaterializeNotPorted
}

// materializeImage fails with errMaterializeNotPorted; see above.
func (c *Client) materializeImage(string, []v1.Layer, int64) error {
	return errMaterializeNotPorted
}
