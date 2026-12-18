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
	"context"
	"fmt"
	"path/filepath"

	"github.com/brig-sh/hull/pkg/store"
	v1 "github.com/google/go-containerregistry/pkg/v1"
)

// canMaterialize says whether this build can turn an image's layers into
// its root filesystem, before a pull fetches anything. Here it can.
func canMaterialize() error {
	return nil
}

// materializeImage unpacks the layers into rootfs/ under the staging
// directory tmpDir, and stamps the tree with the schema that wrote it and
// the number of entries it has.
func (c *Client) materializeImage(_ context.Context, tmpDir, _ string, layers []v1.Layer, totalSize int64) error {
	prog := newProgress(c.Quiet, len(layers), totalSize)
	if err := UnpackLayers(layers, filepath.Join(tmpDir, "rootfs"), prog); err != nil {
		return fmt.Errorf("failed to unpack layers: %w", err)
	}
	prog.done()
	// Stamp the layout version alongside the metadata, so this rootfs is
	// published with the schema it was actually written by.
	if err := store.WriteUnpackSchema(tmpDir); err != nil {
		return fmt.Errorf("failed to stamp the unpack schema: %w", err)
	}
	// And the size of the tree it was published with, so a later pull can tell
	// whether it is still all there.
	if err := store.WriteRootfsEntries(tmpDir); err != nil {
		return fmt.Errorf("failed to record the rootfs entry count: %w", err)
	}
	return nil
}

// commitFailure is the error a failed CommitImage is reported as.
func (c *Client) commitFailure(_ string, err error) error {
	return err
}
