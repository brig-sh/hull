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
//go:build darwin || linux

package main

import (
	"net"
	"sync"
	"testing"
)

// Two gateways starting together on a crashed gateway's socket must not both
// end up listening: the second used to find the socket stale too, unlink the
// first one's fresh socket, and bind its own, leaving the first serving a
// path nobody could reach.
func TestClaimUnixSocketConcurrentClaimsOfAStaleSocket(t *testing.T) {
	dir := shortSocketDir(t)
	for i := range 300 {
		path := socketPath(t, dir, "race.sock")
		staleSocketFile(t, path)
		var wg sync.WaitGroup
		got := make([]net.Listener, 2)
		for g := range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				got[g], _ = claimUnixSocket(path)
			}()
		}
		wg.Wait()
		won := 0
		for _, l := range got {
			if l != nil {
				won++
			}
		}
		for _, l := range got {
			if l != nil {
				_ = l.Close()
			}
		}
		if won != 1 {
			t.Fatalf("attempt %d: %d of 2 concurrent claims of one stale socket succeeded, want exactly 1", i, won)
		}
	}
}
