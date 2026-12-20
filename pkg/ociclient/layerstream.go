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
	"bytes"
	"fmt"
	"io"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/klauspost/compress/gzip"
	"github.com/klauspost/compress/zstd"
)

// layerReadBuffer is how much of the compressed layer is read at a time.
const layerReadBuffer = 1 << 20

var (
	gzipMagic = []byte{0x1f, 0x8b}
	zstdMagic = []byte{0x28, 0xb5, 0x2f, 0xfd}
)

// uncompressedLayer returns the layer's tar stream, read through
// layerReadBuffer.
//
// It decompresses gzip with klauspost/compress rather than the standard
// library, which go-containerregistry uses: on an agent image the standard
// library took half of the unpack.
//
// The compression is told from the stream's first bytes, as
// go-containerregistry tells it: a layer whose media type says gzip is not
// always compressed. The digest check of a remote layer is part of its
// compressed stream, so it holds here as it does for layer.Uncompressed.
func uncompressedLayer(layer v1.Layer) (io.ReadCloser, error) {
	rc, err := layer.Compressed()
	if err != nil {
		return nil, err
	}
	br := bufio.NewReaderSize(rc, layerReadBuffer)
	head, err := br.Peek(len(zstdMagic))
	if err != nil && err != io.EOF {
		_ = rc.Close()
		return nil, fmt.Errorf("failed to read the layer header: %w", err)
	}
	switch {
	case bytes.HasPrefix(head, gzipMagic):
		zr, err := gzip.NewReader(br)
		if err != nil {
			_ = rc.Close()
			return nil, err
		}
		return &layerStream{Reader: zr, close: func() error { _ = zr.Close(); return rc.Close() }}, nil
	case bytes.HasPrefix(head, zstdMagic):
		zr, err := zstd.NewReader(br)
		if err != nil {
			_ = rc.Close()
			return nil, err
		}
		return &layerStream{Reader: zr, close: func() error { zr.Close(); return rc.Close() }}, nil
	default:
		return &layerStream{Reader: br, close: rc.Close}, nil
	}
}

// layerStream is a decompressed layer that closes its source with it.
type layerStream struct {
	io.Reader
	close func() error
}

func (s *layerStream) Close() error { return s.close() }
