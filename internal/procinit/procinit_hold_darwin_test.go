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

package procinit

import (
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/brig-sh/hull/internal/hostproc"
)

// --stop-sandbox outside a sandbox kills the command's group alone, and says
// so: kill(-1) there would reach every process of the user. A test run in a
// sandbox of its own is skipped, since its kill(-1) would reach whatever that
// sandbox lets it signal.
func TestInitStopSandboxOutsideASandbox(t *testing.T) {
	if hostproc.Sandboxed(os.Getpid()) {
		t.Skip("the test runs in a sandbox")
	}
	outside := exec.Command("sleep", "60")
	if err := outside.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = outside.Process.Kill()
		_ = outside.Wait()
	})
	peer, initEnd := holdPair(t)
	cmd := initCommand(t, "--hold-fd", "3", "--stop-sandbox", "--", "sleep", "60")
	var stderr lockedBuffer
	cmd.Stderr = &stderr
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
	if !strings.Contains(stderr.String(), "not in a sandbox") {
		t.Errorf("stderr = %q, want the refusal of --stop-sandbox", stderr.String())
	}
	if err := outside.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("a process outside the init's group was killed: %v", err)
	}
}
