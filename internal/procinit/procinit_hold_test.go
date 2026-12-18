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

//go:build linux || darwin

package procinit

import (
	"bytes"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// holdPair returns the peer end of a socket pair, which the test closes to
// end the hold, and the end the init gets as --hold-fd.
func holdPair(t *testing.T) (peer net.Conn, initEnd *os.File) {
	t.Helper()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	peerFile := os.NewFile(uintptr(fds[0]), "peer")
	initEnd = os.NewFile(uintptr(fds[1]), "init-end")
	peer, err = net.FileConn(peerFile)
	_ = peerFile.Close()
	if err != nil {
		_ = initEnd.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Close() })
	return peer, initEnd
}

// lockedBuffer is a bytes.Buffer an exec.Cmd and a test share.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// waitGone waits up to 5 s for pid to be gone.
func waitGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("pid %d still runs after the init stopped the instance", pid)
}

// When the peer of the held connection closes it, which is the gateway
// ending the instance's proxy member, the init kills the command's group and
// exits 125 at once: the member's port is free from then on.
func TestInitStopsWhenTheHoldEnds(t *testing.T) {
	peer, initEnd := holdPair(t)
	pidFile := filepath.Join(t.TempDir(), "pid")
	script := `sleep 60 & echo $! > "$HULL_TEST_PID"; wait`
	cmd := initCommand(t, "--hold-fd", "3", "--", "/bin/sh", "-c", script)
	cmd.Env = append(cmd.Env, "HULL_TEST_PID="+pidFile)
	var stderr lockedBuffer
	cmd.Stderr = &stderr
	cmd.ExtraFiles = []*os.File{initEnd}
	err := cmd.Start()
	_ = initEnd.Close()
	if err != nil {
		t.Fatal(err)
	}
	waitForFile(t, pidFile)
	time.Sleep(50 * time.Millisecond)
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	child, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatalf("pid file %q: %v", b, err)
	}

	start := time.Now()
	_ = peer.Close()
	if got := waitTimeout(t, cmd, 5*time.Second); got != exitInitFailed {
		t.Fatalf("status %d, want %d", got, exitInitFailed)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("the init took %v to stop after the hold ended", d)
	}
	waitGone(t, child)
	if !strings.Contains(stderr.String(), "proxy member is gone") {
		t.Errorf("stderr = %q, want the reason", stderr.String())
	}
}

// An idle init with a hold stops the same way.
func TestInitIdleStopsWhenTheHoldEnds(t *testing.T) {
	peer, initEnd := holdPair(t)
	cmd := initCommand(t, "--hold-fd", "3")
	cmd.ExtraFiles = []*os.File{initEnd}
	err := cmd.Start()
	_ = initEnd.Close()
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	_ = peer.Close()
	if got := waitTimeout(t, cmd, 5*time.Second); got != exitInitFailed {
		t.Fatalf("status %d, want %d", got, exitInitFailed)
	}
}
