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
	"bufio"
	"compress/gzip"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/brig-sh/hull/internal/ext4img"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/klauspost/compress/zstd"
)

// lowerImageName is the root filesystem image buildLowerImage writes.
const lowerImageName = "rootfs.ext4"

// guestFilesDir is where the files hull needs from the image without a
// rootfs on the host are kept: the image's own etc/passwd, etc/group and
// etc/hosts, resolving a named USER and seeding the instance's hosts file.
const guestFilesDir = "guestfiles"

// guestFiles lists the guest paths captured while the layers are merged.
var guestFiles = []string{"etc/passwd", "etc/group", "etc/hosts"}

// lowerResult is what buildLowerImage reports.
type lowerResult struct {
	// Entries is the number of entries in the merged tree.
	Entries int
	// Size is the length of rootfs.ext4 in bytes.
	Size int64
}

// buildLowerImage turns the layers of an image into one read-only ext4
// image, dstDir/rootfs.ext4, without unpacking anything onto the host.
//
// Each layer blob is downloaded into dstDir and its digest is checked
// against the one the manifest names, retrying a transport failure the way
// an unpack does. The blobs are then read back, decompressed, as the
// reopenable streams ext4img wants, capped at maxLayerBytes each and
// failing once ctx is done, so an interrupt stops the build as well as the
// download. The
// captured etc/passwd, etc/group and etc/hosts are written under
// dstDir/guestfiles, the layer blobs are removed, and every handle opened
// under dstDir is closed before it returns, so the caller can rename the
// directory.
//
// p may be nil. The function has no dependency on the store.
func buildLowerImage(ctx context.Context, layers []v1.Layer, dstDir string, p *Progress) (lowerResult, error) {
	var res lowerResult
	if p != nil {
		p.verb = "downloaded"
	}
	blobs := make([]string, len(layers))
	for i, layer := range layers {
		p.startLayer(i + 1)
		blob := filepath.Join(dstDir, fmt.Sprintf("layer-%d.blob", i))
		if err := fetchLayerWithRetry(ctx, layer, blob, i, p); err != nil {
			return res, fmt.Errorf("failed to fetch layer %d: %w", i, err)
		}
		blobs[i] = blob
	}

	opens := make([]ext4img.Layer, len(blobs))
	for i, blob := range blobs {
		opens[i] = func() (io.ReadCloser, error) { return openLayerBlobCtx(ctx, blob) }
	}

	out, err := os.OpenFile(filepath.Join(dstDir, lowerImageName), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return res, fmt.Errorf("failed to create the root filesystem image: %w", err)
	}
	info, buildErr := ext4img.BuildLower(out, opens, ext4img.LowerOptions{Capture: guestFiles})
	closeErr := out.Close()
	if buildErr != nil {
		return res, fmt.Errorf("failed to build the root filesystem image: %w", buildErr)
	}
	if closeErr != nil {
		return res, fmt.Errorf("failed to write the root filesystem image: %w", closeErr)
	}
	if err := ctx.Err(); err != nil {
		return res, err
	}

	for name, data := range info.Captured {
		dst := filepath.Join(dstDir, guestFilesDir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
			return res, fmt.Errorf("failed to create %s: %w", filepath.Dir(dst), err)
		}
		if err := os.WriteFile(dst, data, 0600); err != nil {
			return res, fmt.Errorf("failed to save %s from the image: %w", name, err)
		}
	}
	for _, blob := range blobs {
		if err := removeRetry(blob); err != nil {
			return res, fmt.Errorf("failed to remove a layer blob: %w", err)
		}
	}
	p.done()
	res.Entries = info.Entries
	res.Size = info.ImageSize
	return res, nil
}

// fetchLayerWithRetry downloads a layer blob, starting over when the
// stream breaks part-way. The reasoning and the set of errors worth a retry
// are those of unpackLayerWithRetry: a stream cut short costs bandwidth,
// and anything else would fail the same way again.
func fetchLayerWithRetry(ctx context.Context, layer v1.Layer, blob string, index int, p *Progress) error {
	var err error
	for attempt := 1; attempt <= layerAttempts; attempt++ {
		err = fetchLayer(ctx, layer, blob, index, p)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil || !isTransientTransportErr(err) || attempt == layerAttempts {
			return err
		}
		backoff := time.Duration(attempt) * time.Second
		log.Warnf("layer %d: %v; retrying in %s (attempt %d/%d)",
			index, err, backoff, attempt+1, layerAttempts)
		p.retryLayer()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
	}
	return err
}

// compressedLayerCap bounds the compressed blob of one layer. A layer may
// expand to layerByteCap, and gzip and zstd add a few bytes per block to
// data they cannot compress, so the cap is layerByteCap with a margin for
// that framing.
func compressedLayerCap() int64 {
	return layerByteCap + layerByteCap/1024 + 1<<20
}

// fetchLayer writes the compressed blob of one layer to path and checks it
// against the layer's digest, hashed with the digest's own algorithm.
//
// The size the manifest declares is checked against compressedLayerCap
// before anything is fetched, and the stream is cut at that cap whatever the
// manifest says, because a layer source need not hold the stream to the
// declared size.
func fetchLayer(ctx context.Context, layer v1.Layer, path string, index int, p *Progress) error {
	want, err := layer.Digest()
	if err != nil {
		return fmt.Errorf("failed to read the layer digest: %w", err)
	}
	h, err := v1.Hasher(want.Algorithm)
	if err != nil {
		return fmt.Errorf("layer %d: digest %s: %w", index, want, err)
	}
	limit := compressedLayerCap()
	size, err := layer.Size()
	if err != nil {
		return fmt.Errorf("failed to read the layer size: %w", err)
	}
	if size > limit {
		return fmt.Errorf("layer %d: the manifest declares %d bytes, above the %d byte limit: %w", index, size, limit, errLayerBomb)
	}
	rc, err := layer.Compressed()
	if err != nil {
		return fmt.Errorf("failed to get layer content: %w", err)
	}
	defer func() { _ = rc.Close() }()
	log.Debugf("Fetching layer %d (%s) to %s", index, want, path)

	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	src := &ctxReader{ctx: ctx, r: &cappedReader{r: &progressReader{r: rc, p: p}, limit: limit}}
	_, copyErr := io.Copy(io.MultiWriter(f, h), src)
	closeErr := f.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want.Hex {
		return fmt.Errorf("layer %d: content is %s:%s, the manifest names %s", index, want.Algorithm, got, want)
	}
	return nil
}

// ctxReader fails reads once its context is done.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(b []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(b)
}

// layerBlob is an uncompressed view of a stored layer blob, which closes
// the decompressor and the file together.
type layerBlob struct {
	io.Reader
	closers []io.Closer
}

func (l *layerBlob) Close() error {
	var err error
	for _, c := range l.closers {
		err = errors.Join(err, c.Close())
	}
	return err
}

// openLayerBlob opens a stored layer blob as an uncompressed tar stream,
// whichever of gzip, zstd or nothing it was stored with, bounded by
// layerByteCap.
func openLayerBlob(path string) (io.ReadCloser, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	br := bufio.NewReaderSize(f, 64<<10)
	magic, _ := br.Peek(4)
	lb := &layerBlob{closers: []io.Closer{f}}
	var r io.Reader = br
	switch {
	case len(magic) >= 2 && magic[0] == 0x1f && magic[1] == 0x8b:
		zr, err := gzip.NewReader(br)
		if err != nil {
			_ = f.Close()
			return nil, err
		}
		lb.closers = append([]io.Closer{zr}, lb.closers...)
		r = zr
	case len(magic) == 4 && magic[0] == 0x28 && magic[1] == 0xb5 && magic[2] == 0x2f && magic[3] == 0xfd:
		zr, err := zstd.NewReader(br)
		if err != nil {
			_ = f.Close()
			return nil, err
		}
		lb.closers = append([]io.Closer{zstdCloser{zr}}, lb.closers...)
		r = zr
	}
	lb.Reader = &cappedReader{r: r, limit: layerByteCap}
	return lb, nil
}

// openLayerBlobCtx is openLayerBlob with reads that fail once ctx is done.
// The ext4 build reads every layer at least twice and runs for minutes on a
// large image; without the check an interrupt would wait for it to end.
func openLayerBlobCtx(ctx context.Context, path string) (io.ReadCloser, error) {
	rc, err := openLayerBlob(path)
	if err != nil {
		return nil, err
	}
	return &layerBlob{Reader: &ctxReader{ctx: ctx, r: rc}, closers: []io.Closer{rc}}, nil
}

type zstdCloser struct{ d *zstd.Decoder }

func (z zstdCloser) Close() error { z.d.Close(); return nil }

// removeRetry removes a file, trying again for a moment when something
// else, a scanner for instance, still has it open.
func removeRetry(path string) error {
	var err error
	for i := 0; i < 10; i++ {
		err = os.Remove(path)
		if err == nil || errors.Is(err, os.ErrNotExist) {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return err
}
