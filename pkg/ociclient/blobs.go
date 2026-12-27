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
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/brig-sh/hull/internal/pullprogress"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/partial"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

// blobConcurrency is how many layers download at the same time.
var blobConcurrency = 4

// errBlobMismatch is a downloaded layer whose size or digest is not the one
// the manifest gives.
var errBlobMismatch = errors.New("downloaded layer does not match its manifest entry")

// blobDir is where the store keeps compressed layers, one file per digest.
func (c *Client) blobDir() string {
	return filepath.Join(c.store.RootDir(), "blobs", "sha256")
}

// fetchBlobs makes sure the store holds every layer's compressed blob, and
// returns the layers read from those files.
//
// A blob is only renamed into place after its size and digest match the
// manifest, and one that an earlier pull fetched is checked again before it is
// reused. An image update downloads only the layers that changed. Missing
// blobs download blobConcurrency at a time.
func (c *Client) fetchBlobs(ctx context.Context, layers []v1.Layer) ([]v1.Layer, error) {
	dir := c.blobDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("failed to create the blob store: %w", err)
	}
	local := make([]v1.Layer, len(layers))
	var missing []int
	var missingBytes int64
	for i, l := range layers {
		bl, have, err := c.storedBlob(l)
		if err != nil {
			return nil, err
		}
		local[i] = bl
		if !have {
			missing = append(missing, i)
			size, _ := l.Size()
			missingBytes += size
		}
	}
	log.Debugf("%d of %d layers to download (%s)", len(missing), len(layers), pullprogress.HumanBytes(missingBytes))
	if len(missing) == 0 {
		return local, nil
	}

	var line *pullprogress.Line
	if !c.Quiet {
		line = pullprogress.New(os.Stderr)
	}
	var got atomic.Int64
	report := func(force bool) {
		if line != nil {
			line.Draw(fmt.Sprintf("pull: downloading %d of %d layers, %s of %s",
				len(missing), len(layers), pullprogress.HumanBytes(got.Load()),
				pullprogress.HumanBytes(missingBytes)), force)
		}
	}
	report(true)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	slots := make(chan struct{}, blobConcurrency)
	var wg sync.WaitGroup
	var once sync.Once
	var firstErr error
	for _, i := range missing {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			defer func() { <-slots }()
			start := time.Now()
			err := c.downloadBlob(ctx, layers[i], func(n int) { got.Add(int64(n)); report(false) })
			log.Debugf("layer %d downloaded in %s (err: %v)", i, time.Since(start).Round(time.Millisecond), err)
			if err != nil {
				once.Do(func() { firstErr = fmt.Errorf("layer %d: %w", i, err); cancel() })
			}
		}(i)
	}
	wg.Wait()
	if line != nil {
		line.Done(fmt.Sprintf("pull: downloaded %d of %d layers, %s",
			len(missing), len(layers), pullprogress.HumanBytes(got.Load())))
	}
	if firstErr != nil {
		return nil, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return local, nil
}

// storedBlob returns the layer as read from the store's copy, and whether
// that copy is there. A file of another size or digest is not the layer, and
// is replaced by the download.
func (c *Client) storedBlob(l v1.Layer) (v1.Layer, bool, error) {
	digest, err := l.Digest()
	if err != nil {
		return nil, false, fmt.Errorf("failed to read the layer digest: %w", err)
	}
	if digest.Algorithm != "sha256" {
		return nil, false, fmt.Errorf("layer %s: only sha256 digests are supported", digest)
	}
	size, err := l.Size()
	if err != nil {
		return nil, false, fmt.Errorf("failed to read the layer size: %w", err)
	}
	mt, err := l.MediaType()
	if err != nil {
		return nil, false, err
	}
	path := filepath.Join(c.blobDir(), digest.Hex)
	bl, err := partial.CompressedToLayer(&blobLayer{path: path, digest: digest, size: size, mediaType: mt})
	if err != nil {
		return nil, false, err
	}
	// A pull reads the blob again for the lower after this, before its image
	// record names it. The time ReuseBlob sets is what keeps prune off it.
	have, err := c.store.ReuseBlob(digest.Hex, size)
	if err != nil {
		return nil, false, err
	}
	// Checked before anything reads the blob: an uncompressed layer can be
	// damaged and still unpack without an error.
	if have {
		if err := verifyBlob(path, digest); err != nil {
			log.Warnf("stored layer %s cannot be used, downloading it again: %v", digest, err)
			have = false
		}
	}
	return bl, have, nil
}

// verifyBlob checks the contents of a stored blob against its digest.
func verifyBlob(path string, want v1.Hash) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.CopyBuffer(h, f, make([]byte, layerReadBuffer)); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want.Hex {
		return fmt.Errorf("its contents have digest sha256:%s", got)
	}
	return nil
}

// downloadBlob writes one layer into the store, retrying a transport
// failure, and reports each chunk to progress.
func (c *Client) downloadBlob(ctx context.Context, l v1.Layer, progress func(int)) error {
	var err error
	for attempt := 1; attempt <= layerAttempts; attempt++ {
		err = c.downloadBlobOnce(l, progress)
		if err == nil || !isTransientTransportErr(err) || attempt == layerAttempts {
			return err
		}
		log.Warnf("layer download: %v; retrying (attempt %d/%d)", err, attempt+1, layerAttempts)
		select {
		case <-time.After(time.Duration(attempt) * time.Second):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return err
}

// downloadBlobOnce downloads the layer to a temporary file beside its place
// in the store, checks it against the manifest, and renames it into place.
//
// Reading stops one byte past the manifest size, so a registry that sends
// more than it promised cannot fill the disk.
func (c *Client) downloadBlobOnce(l v1.Layer, progress func(int)) error {
	want, err := l.Digest()
	if err != nil {
		return err
	}
	size, err := l.Size()
	if err != nil {
		return err
	}
	rc, err := l.Compressed()
	if err != nil {
		return fmt.Errorf("failed to fetch layer %s: %w", want, err)
	}
	defer func() { _ = rc.Close() }()

	var suffix [6]byte
	_, _ = rand.Read(suffix[:])
	dest := filepath.Join(c.blobDir(), want.Hex)
	tmp := fmt.Sprintf("%s.tmp-%d-%s", dest, os.Getpid(), hex.EncodeToString(suffix[:]))
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp) }()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, h, progressWriter(progress)), io.LimitReader(rc, size+1))
	// Without the sync, a crash after the rename can leave a file of the right
	// size with no contents.
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("failed to download layer %s: %w", want, err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); n != size || got != want.Hex {
		return fmt.Errorf("layer %s: got %d bytes with digest sha256:%s, want %d bytes: %w",
			want, n, got, size, errBlobMismatch)
	}
	return os.Rename(tmp, dest)
}

// progressWriter is an io.Writer that only counts.
type progressWriter func(int)

func (p progressWriter) Write(b []byte) (int, error) {
	if p != nil {
		p(len(b))
	}
	return len(b), nil
}

// blobLayer is a compressed layer held in the store's blob directory.
type blobLayer struct {
	path      string
	digest    v1.Hash
	size      int64
	mediaType types.MediaType
}

func (l *blobLayer) Digest() (v1.Hash, error)            { return l.digest, nil }
func (l *blobLayer) Size() (int64, error)                { return l.size, nil }
func (l *blobLayer) MediaType() (types.MediaType, error) { return l.mediaType, nil }
func (l *blobLayer) Compressed() (io.ReadCloser, error)  { return os.Open(l.path) }
