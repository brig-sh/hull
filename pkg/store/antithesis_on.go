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

package store

import "github.com/antithesishq/antithesis-sdk-go/assert"

// Exploration hooks for the Antithesis workloads in antithesis/. Each marks a
// rare branch Antithesis should reach. Built only with the antithesis tag;
// antithesis_off.go makes them no-ops in every other build.

func hookStagingRemade(dir string) {
	assert.Reachable("hull store: a staging directory is swept before its pull locks it, and made again", map[string]any{"dir": dir})
}

func hookCommitDisplaced(digest string) {
	assert.Reachable("hull store: a commit displaces a previous copy of its image", map[string]any{"digest": digest})
}

// hookCommitRolledBack is a guarantee, not an exploration mark: under the
// store lock nothing else should stand in the way of publishing the image,
// whether or not a previous copy was displaced first.
func hookCommitRolledBack(digest string, err error) {
	assert.Unreachable("hull store: a commit fails to publish its image", map[string]any{"digest": digest, "error": err.Error()})
}

func hookSweepSkippedHeld(name string) {
	assert.Reachable("hull store: a sweep leaves a staging directory a live pull holds", map[string]any{"name": name})
}
