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

//go:build darwin || linux || windows

package main

import (
	"context"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// claimants are the two ways a gateway claims a socket.
var claimants = []struct {
	name  string
	claim func(string) (net.Listener, error)
}{
	{"gateway", claimUnixSocket},
	{"API", claimOwnerOnlyUnixSocket},
}

// Two gateways starting together on a crashed gateway's socket must not both
// end up listening. Without the claim the second could find the socket stale
// too, wait while the first removed it and bound its own, and then unlink
// the first one's fresh socket and bind in its place, leaving the first
// serving a path nobody could reach. The test holds the claimants in exactly
// that order: whichever finds the socket stale first waits for the other to
// find it stale too (or to give up), and the second waits for the first to
// return before it removes anything.
func TestConcurrentClaimsOfAStaleSocket(t *testing.T) {
	for _, tc := range claimants {
		t.Run(tc.name, func(t *testing.T) {
			dir := shortSocketDir(t)
			for i := range 10 {
				path := socketPath(t, dir, fmt.Sprintf("race%d.sock", i))
				staleSocketFile(t, path)

				var found atomic.Int32
				second := make(chan struct{})
				returned := make(chan struct{}, 2)
				staleSocketFound = func(p string) {
					if p != path {
						return
					}
					if found.Add(1) == 1 {
						select {
						case <-second:
						case <-returned:
						case <-time.After(10 * time.Second):
							t.Error("the second claimant neither found the socket stale nor returned")
						}
						return
					}
					close(second)
					select {
					case <-returned:
					case <-time.After(10 * time.Second):
						t.Error("the first claimant did not return")
					}
				}
				t.Cleanup(func() { staleSocketFound = func(string) {} })

				var wg sync.WaitGroup
				got := make([]net.Listener, 2)
				for g := range 2 {
					wg.Add(1)
					go func() {
						defer wg.Done()
						got[g], _ = tc.claim(path)
						returned <- struct{}{}
					}()
				}
				wg.Wait()
				won := 0
				for _, l := range got {
					if l != nil {
						won++
					}
				}
				if won == 1 {
					if c, err := net.Dial("unix", path); err != nil {
						t.Errorf("attempt %d: the winning claim is not reachable at %s: %v", i, path, err)
					} else {
						_ = c.Close()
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
		})
	}
}

// A gateway removes its sockets while it still holds their claims. Whatever
// it removed after letting a claim go could be the socket of the next
// gateway to claim that path: here a successor claims each socket the moment
// the gateway lets it go, and every successor's socket has to outlive the
// gateway's teardown.
func TestGatewayTeardownLeavesASuccessorsSocket(t *testing.T) {
	dir := shortSocketDir(t)
	sock := socketPath(t, dir, "gw.sock")
	api := socketPath(t, dir, "gw.api")
	qemu := qemuGatewaySock(sock)

	var mu sync.Mutex
	successors := map[string]net.Listener{}
	socketClaimReleased = func(p string) {
		claim := claimUnixSocket
		switch p {
		case api:
			claim = claimOwnerOnlyUnixSocket
		case sock, qemu:
		default:
			return
		}
		l, err := claim(p)
		if err != nil {
			t.Errorf("claim %s once the gateway let it go: %v", p, err)
			return
		}
		mu.Lock()
		successors[p] = l
		mu.Unlock()
	}
	t.Cleanup(func() {
		socketClaimReleased = func(string) {}
		for _, l := range successors {
			_ = l.Close()
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- runGateway(ctx, sock, api, qemu, "10.87.0.0/24", "10.87.0.1", nil, nil, nil, 0, nil, nil)
	}()
	for _, p := range []string{sock, api, qemu} {
		deadline := time.Now().Add(10 * time.Second)
		for {
			c, err := net.Dial("unix", p)
			if err == nil {
				_ = c.Close()
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the gateway did not come up on %s: %v", p, err)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runGateway: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the gateway did not stop")
	}

	mu.Lock()
	defer mu.Unlock()
	for _, p := range []string{sock, api, qemu} {
		if successors[p] == nil {
			t.Errorf("no successor claimed %s", p)
			continue
		}
		c, err := net.Dial("unix", p)
		if err != nil {
			t.Errorf("the gateway's teardown removed the successor's socket at %s: %v", p, err)
			continue
		}
		_ = c.Close()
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
