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

//go:build antithesis

package ociclient

import "github.com/antithesishq/antithesis-sdk-go/assert"

// Exploration hooks for the Antithesis workloads in antithesis/. Each marks a
// rare branch Antithesis should reach. Built only with the antithesis tag;
// antithesis_off.go makes them no-ops in every other build.

func hookLayerRetried(index int, err error) {
	assert.Reachable("hull pull: a layer is fetched again after a transport error", map[string]any{"layer": index, "error": err.Error()})
}

func hookHeldKept(digest string) {
	assert.Reachable("hull pull: an image an instance holds is kept instead of the pulled copy", map[string]any{"digest": digest})
}
