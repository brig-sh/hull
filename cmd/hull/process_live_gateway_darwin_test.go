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
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// When the gateway ends a process instance's proxy member, the instance
// stops: the init kills its sandbox, a process that left the command's group
// included, and an exec running in a sandbox of its own is stopped by its
// hull exec. A process of the user outside the instance is left alone, which
// is what confines the init's kill(-1) to its own sandbox.
func TestLiveGatewayLossStopsTheInstance(t *testing.T) {
	storeDir := liveStore(t, false)
	vn := liveProxyNetwork(t)
	sock, stopGateway := proxyTestGateway(t, vn)

	outside := exec.Command("/bin/sleep", "300")
	if err := outside.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = outside.Process.Kill()
		_ = outside.Wait()
	})

	// set -m puts each background job in a group of its own, out of the
	// command's group the init kills first.
	s, state := liveRun(t, storeDir, "lost", "--gateway-sock", sock, "--exec-host", "/bin/sh", "--", "-c",
		"set -m; /bin/sleep 300 & /bin/sleep 301 & wait")
	awaitProxyMembers(t, vn, state.ID, 1, liveWait)

	type result struct {
		out string
		err error
	}
	// hull exec ends hull with the command's status; here it reports it.
	execStatus := make(chan int, 1)
	prevExit := exitWithStatus
	exitWithStatus = func(code int) { execStatus <- code }
	t.Cleanup(func() { exitWithStatus = prevExit })
	execDone := make(chan result, 1)
	go func() {
		out, err := liveHull(storeDir, "exec", state.ID, "/bin/sleep", "302")
		execDone <- result{out, err}
	}()
	waitFor(t, "the instance's processes", func() bool { return len(processMembers(s, state)) >= 4 })
	t.Logf("before: %v", processMembers(s, state))

	stopGateway()
	// The detached run's process is the test's child here, so the test
	// reaps it, as launchd does once a real hull has exited.
	ws, ok := reap(state.PID, liveWait)
	if !ok {
		t.Fatal("the init still runs after the gateway ended the member")
	}
	// kill(-1) on macOS takes the sender too, so the init ends by SIGKILL.
	if !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		t.Errorf("the init ended with %#x, want killed by SIGKILL", int(ws))
	}
	select {
	case r := <-execDone:
		code := -1
		select {
		case code = <-execStatus:
		default:
		}
		t.Logf("exec ended: status %d, %v %s", code, r.err, r.out)
	case <-time.After(liveWait):
		t.Fatal("the exec still runs after the gateway ended the member")
	}
	waitFor(t, "no process of the instance", func() bool { return len(processMembers(s, state)) == 0 })
	if err := outside.Process.Signal(syscall.Signal(0)); err != nil {
		t.Errorf("a process outside the instance was killed: %v", err)
	}
	log, err := os.ReadFile(state.LogFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(log), "proxy member is gone") {
		t.Errorf("the log does not say why the instance stopped:\n%s", log)
	}
}
