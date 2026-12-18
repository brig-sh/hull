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

package main

import (
	"fmt"
	"runtime"
	"strings"

	"github.com/brig-sh/hull/internal/isolation"
	"github.com/brig-sh/hull/pkg/store"
)

// inspectSource is what an instance runs: an image, or a host binary.
type inspectSource struct {
	// Type is image or host.
	Type   string `json:"type"`
	Digest string `json:"digest,omitempty"`
	Path   string `json:"path,omitempty"`
	// SHA256 is the host binary's digest in hex, as the run recorded it.
	SHA256 string `json:"sha256,omitempty"`
}

// inspectRecord is what `hull inspect` prints: the instance record, with the
// isolation spelled out even for a record from before the field, the
// boundary that isolation puts around the workload, and its source.
//
// The outer Isolation shadows the record's omitempty one, so an old record
// prints "isolation": "microvm" rather than nothing. The record's other
// fields print as the record has them: init, idle, userns, usernsFallback
// and proxyAddr only when the run set them.
type inspectRecord struct {
	*store.InstanceState
	Isolation string             `json:"isolation"`
	Boundary  isolation.Boundary `json:"boundary"`
	Source    inspectSource      `json:"source"`
}

// newInspectRecord builds the inspect output of state. A record whose
// isolation this hull does not know is refused, not printed as a microVM.
func newInspectRecord(state *store.InstanceState) (inspectRecord, error) {
	iso, err := isolation.OfRecord(state.Isolation)
	if err != nil {
		return inspectRecord{}, fmt.Errorf("instance %s: %w", state.ID, err)
	}
	src := inspectSource{Type: "image", Digest: state.ImageDigest}
	if state.HostBinary != "" {
		src = inspectSource{
			Type:   "host",
			Path:   state.HostBinary,
			SHA256: strings.TrimPrefix(state.HostBinaryDigest, "sha256:"),
		}
	}
	return inspectRecord{
		InstanceState: state,
		Isolation:     iso,
		Boundary:      isolation.BoundaryOf(iso, runtime.GOOS),
		Source:        src,
	}, nil
}
