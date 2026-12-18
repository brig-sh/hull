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
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/brig-sh/hull/pkg/store"
	v1 "github.com/google/go-containerregistry/pkg/v1"
)

// On Windows the layers of a Linux image are never unpacked onto NTFS. A
// pull builds its root filesystem as one ext4 image, rootfs.ext4, straight
// from the layer tars, and the guest boots it as a virtio-blk disk under a
// per-instance writable upper. An image built for Windows, which a process
// instance runs on the host, is unpacked as it is into rootfs\ (see
// nativeimage.go).

// canMaterialize says whether this build can turn an image's layers into
// its root filesystem. It can.
func canMaterialize() error {
	return nil
}

// materializeImage builds the image's root filesystem in the staging
// directory tmpDir: rootfs.ext4 and guestfiles/ for a Linux image, rootfs\
// for a Windows one. It stamps the directory with the schema and what the
// pull recorded of the tree. The caller publishes the directory.
func (c *Client) materializeImage(ctx context.Context, tmpDir, imageOS string, layers []v1.Layer, totalSize int64) error {
	prog := newProgress(c.Quiet, len(layers), totalSize)
	if imageOS == "windows" {
		entries, err := unpackNative(ctx, layers, tmpDir, prog)
		if err != nil {
			return err
		}
		if err := store.WriteUnpackSchema(tmpDir); err != nil {
			return fmt.Errorf("failed to stamp the image layout: %w", err)
		}
		return store.WriteNativeRecord(tmpDir, entries)
	}
	res, err := buildLowerImage(ctx, layers, tmpDir, prog)
	if err != nil {
		return err
	}
	if err := store.WriteUnpackSchema(tmpDir); err != nil {
		return fmt.Errorf("failed to stamp the image layout: %w", err)
	}
	if err := store.WriteLowerRecord(tmpDir, res.Entries); err != nil {
		return err
	}
	return nil
}

// unpackNative downloads each layer, checks its digest, and applies it in
// order to dstDir\rootfs (see applyNativeLayer). It returns the number of
// entries in the tree.
func unpackNative(ctx context.Context, layers []v1.Layer, dstDir string, p *Progress) (int, error) {
	if p != nil {
		p.verb = "downloaded"
	}
	rootDir := filepath.Join(dstDir, store.NativeRootfsDir)
	if err := os.Mkdir(rootDir, 0o700); err != nil {
		return 0, fmt.Errorf("failed to create the image root: %w", err)
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return 0, err
	}
	defer func() { _ = root.Close() }()
	for i, layer := range layers {
		p.startLayer(i + 1)
		blob := filepath.Join(dstDir, fmt.Sprintf("layer-%d.blob", i))
		if err := fetchLayerWithRetry(ctx, layer, blob, i, p); err != nil {
			return 0, fmt.Errorf("failed to fetch layer %d: %w", i, err)
		}
		rc, err := openLayerBlobCtx(ctx, blob)
		if err != nil {
			return 0, fmt.Errorf("failed to open layer %d: %w", i, err)
		}
		err = applyNativeLayer(root, &cappedReader{r: rc, limit: layerByteCap})
		_ = rc.Close()
		if err != nil {
			return 0, fmt.Errorf("failed to apply layer %d: %w", i, err)
		}
		if err := removeRetry(blob); err != nil {
			return 0, fmt.Errorf("failed to remove a layer blob: %w", err)
		}
	}
	p.done()
	return store.CountTree(rootDir)
}

// commitFailure adds the instances that hold the image to a failed
// CommitImage. A directory cannot be renamed on Windows while a process has
// a file below it open without delete sharing, and a running VM may be one
// (hvi was seen to open its lower with FILE_SHARE_DELETE, which lets the
// name go but still refuses the rename of the directory; see case 3 of the
// spike findings). Whether the holders are the cause is not claimed: the
// error names them so the way out is visible.
func (c *Client) commitFailure(digest string, err error) error {
	holders, herr := c.store.ImageHolders(digest)
	if herr != nil || len(holders) == 0 {
		return err
	}
	ids := make([]string, 0, len(holders))
	for _, h := range holders {
		ids = append(ids, h.ID)
	}
	return fmt.Errorf("%w; instances %s refer to image %s, stop and remove them with `hull rm --force`, then pull again",
		err, strings.Join(ids, ", "), digest)
}
