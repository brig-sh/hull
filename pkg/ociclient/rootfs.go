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
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/brig-sh/hull/pkg/store"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/crane"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/partial"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

// ErrLayerNotStored is a layer the store no longer holds, when the caller did
// not allow a download.
var ErrLayerNotStored = errors.New("layer is not in the store")

const (
	// rootfsLockName is the lock that makes concurrent runs unpack once.
	rootfsLockName = "rootfs.lock"
	// rootfsStagingName is what rootfs/ is called while it is unpacked.
	rootfsStagingName = "rootfs.tmp"
)

// EnsureRootfs unpacks the image's rootfs/ when the image was published
// without one. The ext4 image stays, and is still the newer of the two.
//
// The layers come from the store. One that is missing or damaged is
// downloaded from the repository the image was pulled from, unless download is
// false. The tree is unpacked beside its final name and renamed into place
// last, so rootfs/ is whole whenever it is there.
func (c *Client) EnsureRootfs(ctx context.Context, digest string, download bool) error {
	if err := store.ValidateImageDigest(digest); err != nil {
		return err
	}
	if c.store.HasRootfs(digest) {
		return nil
	}
	imageDir := c.store.ImageDir(digest)
	unlock, err := lockRootfs(ctx, filepath.Join(imageDir, rootfsLockName))
	if err != nil {
		return err
	}
	defer unlock()
	// Another run may have unpacked it while this one waited.
	if c.store.HasRootfs(digest) {
		return nil
	}
	before, err := os.Stat(imageDir)
	if err != nil {
		return err
	}
	img, err := c.store.GetImage(digest)
	if err != nil {
		return err
	}
	if len(img.Layers) == 0 {
		return fmt.Errorf("image %s records no layers to unpack; remove it with `hull rmi` and pull it again", digest)
	}
	layers := make([]v1.Layer, len(img.Layers))
	var bytes int64
	for i, d := range img.Layers {
		if layers[i], err = c.recordedLayer(ctx, img.Ref, d, download); err != nil {
			return fmt.Errorf("unpack image %s: %w", digest, err)
		}
		size, err := layers[i].Size()
		if err != nil {
			return err
		}
		bytes += size
	}

	// Under the lock, what is here was left by a run that died.
	staging := filepath.Join(imageDir, rootfsStagingName)
	if err := store.RemoveTree(staging); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove a leftover rootfs: %w", err)
	}
	defer func() { _ = store.RemoveTree(staging) }()
	prog := newProgress(c.Quiet, len(layers), bytes)
	if err := UnpackLayers(layers, staging, prog); err != nil {
		return fmt.Errorf("unpack image %s: %w", digest, err)
	}
	prog.done()
	if err := ctx.Err(); err != nil {
		return err
	}
	// A removal and a new pull can put another image at the same path. The
	// tree moved away with the old one then, and the calls below fail; the
	// check gives that failure a name.
	if now, err := os.Stat(imageDir); err != nil || !os.SameFile(before, now) {
		return fmt.Errorf("image %s was replaced while it was unpacked; run it again", digest)
	}
	if err := store.WriteTreeEntries(imageDir, staging); err != nil {
		return err
	}
	if err := os.Rename(staging, c.store.ImageRootfsDir(digest)); err != nil {
		return fmt.Errorf("install the rootfs of image %s: %w", digest, err)
	}
	return nil
}

// recordedLayer returns a layer an image record names, read from the store's
// copy. A copy that is missing or does not match its digest is downloaded
// first.
func (c *Client) recordedLayer(ctx context.Context, ref, digest string, download bool) (v1.Layer, error) {
	want, err := v1.NewHash(digest)
	if err != nil {
		return nil, fmt.Errorf("the image record names a bad layer digest: %w", err)
	}
	if l, err := c.verifiedBlob(want); err == nil {
		return l, nil
	} else if !download {
		return nil, fmt.Errorf("%w: %s (%w)", ErrLayerNotStored, digest, err)
	}
	if err := c.downloadRecorded(ctx, ref, digest); err != nil {
		return nil, fmt.Errorf("download layer %s: %w", digest, err)
	}
	return c.verifiedBlob(want)
}

// verifiedBlob returns the store's copy of a layer after checking its
// contents, with no need for the manifest.
func (c *Client) verifiedBlob(digest v1.Hash) (v1.Layer, error) {
	if digest.Algorithm != "sha256" {
		return nil, fmt.Errorf("layer %s: only sha256 digests are supported", digest)
	}
	path := filepath.Join(c.blobDir(), digest.Hex)
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	have, err := c.store.ReuseBlob(digest.Hex, fi.Size())
	if err != nil {
		return nil, err
	}
	if !have {
		return nil, os.ErrNotExist
	}
	if err := verifyBlob(path, digest); err != nil {
		return nil, err
	}
	// The reader tells the compression from the contents, not from the type.
	return partial.CompressedToLayer(&blobLayer{
		path: path, digest: digest, size: fi.Size(), mediaType: types.OCILayer,
	})
}

// downloadRecorded puts one layer of the repository ref names into the store.
func (c *Client) downloadRecorded(ctx context.Context, ref, digest string) error {
	if err := os.MkdirAll(c.blobDir(), 0o700); err != nil {
		return fmt.Errorf("failed to create the blob store: %w", err)
	}
	repo := store.ParseReference(ref).Repository
	get := func(auth crane.Option) error {
		l, err := crane.PullLayer(repo+"@"+digest, registryTransport(), crane.WithContext(ctx), auth)
		if err != nil {
			return err
		}
		return c.downloadBlob(ctx, l, func(int) {})
	}
	err := get(crane.WithAuthFromKeychain(authn.DefaultKeychain))
	if err != nil && strings.Contains(err.Error(), "error getting credentials") {
		// As in PullPlatform: a locked keychain must not stop a public image.
		err = get(crane.WithAuth(authn.Anonymous))
	}
	return err
}

// lockRootfs takes an exclusive lock on path, polling so that a cancelled run
// stops waiting.
func lockRootfs(ctx context.Context, path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock %s: %w", path, err)
	}
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { _ = f.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			_ = f.Close()
			return nil, fmt.Errorf("lock %s: %w", path, err)
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}
