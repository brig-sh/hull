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
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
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
		done <- runGateway(ctx, sock, api, qemu, "10.87.0.0/24", "10.87.0.1", nil, nil, nil, 0, nil, false, nil)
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

// A claim file is the owner's alone: another user who could open it could
// flock it, and keep every gateway of the owner's off the socket path.
func TestSocketClaimIsOwnerOnly(t *testing.T) {
	dir := shortSocketDir(t)
	for _, tc := range claimants {
		t.Run(tc.name, func(t *testing.T) {
			path := socketPath(t, dir, tc.name+".sock")
			l, err := tc.claim(path)
			if err != nil {
				t.Fatalf("claim: %v", err)
			}
			t.Cleanup(func() { _ = l.Close() })
			fi, err := os.Stat(path + socketClaimSuffix)
			if err != nil {
				t.Fatal(err)
			}
			if got := fi.Mode().Perm(); got != 0o600 {
				t.Errorf("claim file mode is %o, want 600", got)
			}
		})
	}
}

// The claim file is created 0600 whatever the umask: one that takes the
// owner's write bit must not leave it 0400.
func TestSocketClaimModeIgnoresTheUmask(t *testing.T) {
	path := socketPath(t, shortSocketDir(t), "umask.sock") + socketClaimSuffix
	old := unix.Umask(0o277)
	f, err := openSocketClaim(path)
	unix.Umask(old)
	if err != nil {
		t.Fatalf("openSocketClaim: %v", err)
	}
	_ = f.Close()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0o600 {
		t.Errorf("claim file mode is %o under umask 277, want 600", got)
	}
}

// brig takes a blocking flock on <gateway socket>.lock around starting and
// stopping its shared gateway. The claim must not be that file: a gateway
// holding it for its whole life had brig wait on it forever, and a brig
// holding it while it started the gateway had the gateway refuse to start.
// Two claimants of one socket still exclude each other.
func TestSocketClaimLeavesBrigsLockAlone(t *testing.T) {
	dir := shortSocketDir(t)
	for _, tc := range claimants {
		t.Run(tc.name, func(t *testing.T) {
			path := socketPath(t, dir, tc.name+".sock")
			brig, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = brig.Close() })
			if err := unix.Flock(int(brig.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
				t.Fatalf("flock %s.lock: %v", path, err)
			}

			l, err := tc.claim(path)
			if err != nil {
				t.Fatalf("claim with brig holding %s.lock: %v", path, err)
			}
			if _, err := tc.claim(path); err == nil {
				t.Error("a second claim succeeded while the first is held")
			}
			if err := unix.Flock(int(brig.Fd()), unix.LOCK_UN); err != nil {
				t.Fatal(err)
			}
			// brig's flock is blocking; here a held lock fails instead of
			// hanging the test.
			again, err := os.OpenFile(path+".lock", os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = again.Close() })
			if err := unix.Flock(int(again.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
				t.Errorf("brig cannot lock %s.lock while the claim is held: %v", path, err)
			}
			_ = l.Close()
			l, err = tc.claim(path)
			if err != nil {
				t.Fatalf("claim after the first was closed: %v", err)
			}
			_ = l.Close()
		})
	}
}

// The claim file is opened without following a link or blocking on a FIFO:
// either, planted at the claim's name, is refused.
func TestSocketClaimRefusesALinkOrAFIFO(t *testing.T) {
	dir := shortSocketDir(t)
	t.Run("symlink", func(t *testing.T) {
		path := socketPath(t, dir, "link.sock")
		target := filepath.Join(dir, "target")
		if err := os.WriteFile(target, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, path+socketClaimSuffix); err != nil {
			t.Fatal(err)
		}
		if l, err := claimUnixSocket(path); err == nil {
			_ = l.Close()
			t.Error("the claim followed a symlink planted at its name")
		}
	})
	t.Run("FIFO", func(t *testing.T) {
		path := socketPath(t, dir, "fifo.sock")
		if err := unix.Mkfifo(path+socketClaimSuffix, 0o600); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			l, err := claimUnixSocket(path)
			if err == nil {
				_ = l.Close()
			}
			done <- err
		}()
		select {
		case err := <-done:
			if err == nil {
				t.Error("the claim took a FIFO for its lock file")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the claim blocked opening a FIFO planted at its name")
		}
	})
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

// A gateway that ends stops its network's stack. One left running costs the
// tests after it: built with -race for arm64, an idle stack keeps every CPU
// busy (see netgw.Network.Close).
func TestGatewayTeardownStopsItsStack(t *testing.T) {
	const processor = "gvisor.dev/gvisor/pkg/tcpip/transport/tcp.(*processor)"
	sock := socketPath(t, shortSocketDir(t), "gw.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- runGateway(ctx, sock, "", "", "10.87.0.0/24", "10.87.0.1", nil, nil, nil, 0, nil, false, nil)
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		c, err := net.Dial("unix", sock)
		if err == nil {
			_ = c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the gateway did not come up on %s: %v", sock, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Without this the check below would pass once gVisor renamed the type.
	if len(goroutinesOf(processor)) == 0 {
		t.Fatalf("a running gateway has no goroutine of %s", processor)
	}

	cancel()
	err := <-done
	if err != nil {
		t.Fatalf("runGateway: %v", err)
	}
	deadline = time.Now().Add(10 * time.Second)
	for {
		left := goroutinesOf(processor)
		if len(left) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d goroutines of the gateway's stack still run, the first:\n\n%s", len(left), left[0])
		}
		time.Sleep(10 * time.Millisecond)
	}
}
