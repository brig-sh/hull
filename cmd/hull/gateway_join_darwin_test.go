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

//go:build darwin

package main

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// countingUnixListener listens at path and counts the connections it takes.
// It holds each one open until the test ends, as a gateway holds a member's,
// so a join can finish sending.
func countingUnixListener(t *testing.T, path string) *atomic.Int32 {
	t.Helper()
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	var n atomic.Int32
	var mu sync.Mutex
	var conns []net.Conn
	done := make(chan struct{})
	t.Cleanup(func() {
		_ = l.Close()
		<-done
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	go func() {
		defer close(done)
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			n.Add(1)
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	return &n
}

// A vz join (joinGateway) and a qemu or hvi join (preflightStreamGateway)
// dial only a socket verifyControlSocket passes. A socket in a directory
// another user may enter, as a shared /tmp path is, is refused before any
// connection reaches it: whoever served it would get the guest's frames.
func TestGatewayJoinsVerifyTheSocket(t *testing.T) {
	dir := shortSocketDir(t)
	control := filepath.Join(dir, "gw.sock")
	vz := countingUnixListener(t, control)
	stream := countingUnixListener(t, qemuGatewaySock(control))

	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := joinGateway(control); err == nil || !strings.Contains(err.Error(), "owner-only") {
		t.Errorf("joinGateway in a directory others may enter: %v, want a refusal", err)
	}
	if _, err := preflightStreamGateway(control); err == nil || !strings.Contains(err.Error(), "owner-only") {
		t.Errorf("preflightStreamGateway in a directory others may enter: %v, want a refusal", err)
	}
	time.Sleep(100 * time.Millisecond)
	if vz.Load() != 0 || stream.Load() != 0 {
		t.Fatalf("a refused join reached the sockets: control %d, stream %d", vz.Load(), stream.Load())
	}

	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	qsock, err := preflightStreamGateway(control)
	if err != nil || qsock != qemuGatewaySock(control) {
		t.Fatalf("preflightStreamGateway in an owner-only directory: %q, %v", qsock, err)
	}
	f, conn, err := joinGateway(control)
	if err != nil {
		t.Fatalf("joinGateway in an owner-only directory: %v", err)
	}
	_ = f.Close()
	_ = conn.Close()

	gone := filepath.Join(dir, "gone.sock")
	if _, _, err := joinGateway(gone); err == nil || !strings.Contains(err.Error(), "failed to reach network gateway") {
		t.Errorf("joinGateway with no socket: %v, want a gateway that is not up", err)
	}
	if _, err := preflightStreamGateway(gone); err == nil || !strings.Contains(err.Error(), "failed to reach network gateway") {
		t.Errorf("preflightStreamGateway with no socket: %v, want a gateway that is not up", err)
	}
}
