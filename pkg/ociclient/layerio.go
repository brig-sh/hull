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
	"io"
	"strings"
)

// layerAttempts is how many times a single layer is re-fetched before the pull
// gives up.
const layerAttempts = 4

// isTransientTransportErr reports whether an error is a stream or connection
// failure worth retrying rather than a problem with the content itself.
func isTransientTransportErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || transientOSErr(err) ||
		errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	msg := err.Error()
	for _, sub := range []string{
		"PROTOCOL_ERROR",
		"stream error",
		"unexpected EOF",
		"connection reset",
		"broken pipe",
		"INTERNAL_ERROR",
		"http2:",
		"TLS handshake timeout",
		"i/o timeout",
	} {
		if strings.Contains(msg, sub) {
			return true
		}
	}
	return false
}

// errLayerBomb is what a capped reader hands back once a layer has produced
// more than the budget. It exists as a value rather than a message so the
// classification below can tell it apart from everything else with errors.Is
// -- a bomb must never be mistaken for the expected chown refusal and quietly
// carried on from.
var errLayerBomb = errors.New("layer exceeds the decompression limit")

// cappedReader stops a stream once it has produced more than limit bytes.
//
// It is what bounds containerd's archive.Apply, which has no limit of its own
// and is the pass that actually runs first: an adversarial layer measured
// 1,048,576 bytes on disk against a 16-byte budget before the manual
// extractor's own cap was ever reached, because that cap only governs the
// second pass. Truncating the stream mid-entry is fine here precisely because
// tripping the cap fails the whole pull -- the half-written rootfs is thrown
// away, never handed to a guest.
//
// tripped is read after archive.Apply returns rather than relying on the
// returned error: containerd is free to wrap, replace or swallow a read error
// on its way out, and the fact that we cut the stream is ours to remember.
type cappedReader struct {
	r       io.Reader
	limit   int64
	n       int64
	tripped bool
}

func (c *cappedReader) Read(b []byte) (int, error) {
	if c.tripped {
		return 0, errLayerBomb
	}
	n, err := c.r.Read(b)
	c.n += int64(n)
	if c.n > c.limit {
		c.tripped = true
		return n, errLayerBomb
	}
	return n, err
}

// maxLayerBytes bounds what one layer may expand into; see maxLayerEntries
// in unpack.go for the reasoning behind both numbers.
const maxLayerBytes int64 = 16 << 30

// layerByteCap is the cap the readers use. Only a test assigns to it, to
// shrink it to a size it can reach.
var layerByteCap = maxLayerBytes
