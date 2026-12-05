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
	"os"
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

// The API socket's claim is serialized the same way.
func TestClaimOwnerOnlyUnixSocketConcurrentClaimsOfAStaleSocket(t *testing.T) {
	dir := shortSocketDir(t)
	for i := range 300 {
		path := socketPath(t, dir, "api.sock")
		_ = os.Remove(path) // the gateway removes the API socket, not Close
		staleSocketFile(t, path)
		var wg sync.WaitGroup
		got := make([]net.Listener, 2)
		for g := range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				got[g], _ = claimOwnerOnlyUnixSocket(path)
			}()
		}
		wg.Wait()
		won := 0
		for _, l := range got {
			if l != nil {
				won++
				_ = l.Close()
			}
		}
		if won != 1 {
			t.Fatalf("attempt %d: %d of 2 concurrent claims of one stale socket succeeded, want exactly 1", i, won)
		}
	}
}

// The claim lock file is readable by other users, so one left in a shared
// directory does not lock them out of the path for good.
func TestSocketClaimLockIsReadableByOthers(t *testing.T) {
	dir := shortSocketDir(t)
	path := socketPath(t, dir, "shared.sock")
	l, err := claimUnixSocket(path)
	if err != nil {
		t.Fatalf("claimUnixSocket: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })
	fi, err := os.Stat(path + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm()&0o044 != 0o044 {
		t.Errorf("claim lock mode is %o, want group and others able to read it", fi.Mode().Perm())
	}
}

// Closing a claimed listener twice at once, as an http.Server and the
// gateway's own deferred close do, must be safe under the race detector.
func TestClaimedListenerClosesConcurrently(t *testing.T) {
	dir := shortSocketDir(t)
	l, err := claimUnixSocket(socketPath(t, dir, "close.sock"))
	if err != nil {
		t.Fatalf("claimUnixSocket: %v", err)
	}
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = l.Close()
		}()
	}
	wg.Wait()
}
