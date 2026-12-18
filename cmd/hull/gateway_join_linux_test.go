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

//go:build linux

package main

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// ownerOnlyTempDir is a t.TempDir nobody else may enter, as a gateway's
// socket directory must be. t.TempDir makes it with mode 0777 less the umask.
func ownerOnlyTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// hvi's stream socket and a process instance's control socket are checked as
// a proxy member's is (verifyControlSocket) before the run dials them: a
// socket in a directory another user may enter is refused, and no
// connection reaches it.
func TestGatewayChecksVerifyTheSocket(t *testing.T) {
	dir := ownerOnlyTempDir(t)
	control := filepath.Join(dir, "gw.sock")
	var reached atomic.Int32
	for _, path := range []string{control, qemuGatewaySock(control)} {
		l, err := net.Listen("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.Close() })
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				reached.Add(1)
				_ = c.Close()
			}
		}()
	}
	if err := checkGatewaySock(qemuGatewaySock(control)); err != nil {
		t.Fatalf("hvi's socket in an owner-only directory: %v", err)
	}
	if err := checkGatewayControl(control); err != nil {
		t.Fatalf("the control socket in an owner-only directory: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	before := reached.Load()

	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if err := checkGatewaySock(qemuGatewaySock(control)); err == nil || !strings.Contains(err.Error(), "owner-only") {
		t.Errorf("hvi's socket in a directory others may enter: %v, want a refusal", err)
	}
	if err := checkGatewayControl(control); err == nil || !strings.Contains(err.Error(), "owner-only") {
		t.Errorf("the control socket in a directory others may enter: %v, want a refusal", err)
	}
	time.Sleep(50 * time.Millisecond)
	if got := reached.Load(); got != before {
		t.Errorf("a refused check reached the sockets %d times", got-before)
	}
}
