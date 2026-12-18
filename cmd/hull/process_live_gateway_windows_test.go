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

//go:build windows

package main

import (
	"strings"
	"testing"
	"time"
)

// When the gateway ends a process instance's proxy member, the instance
// stops: its relay would otherwise carry the member's port to whatever local
// process took it next. A foreground run fails naming the gateway; a
// detached one is recorded stopped with status 125 by hull __process-host.
func TestLiveProxyGatewayLossWindows(t *testing.T) {
	liveSkip(t)
	vn := liveProxyNetwork(t)
	ref := serveProbeIndex(t, true)
	storeDir := liveShortStore(t)

	t.Run("foreground", func(t *testing.T) {
		sock, stop := proxyTestGateway(t, vn)
		type result struct {
			out string
			err error
		}
		done := make(chan result, 1)
		go func() {
			out, err := liveHull(t, storeDir, "run", "--isolation", "process", "--name", "glfg", "--gateway-sock", sock,
				ref, "sleep:300")
			done <- result{out, err}
		}()
		t.Cleanup(func() { _, _ = liveHull(t, storeDir, "rm", "--force", "glfg") })
		awaitProxyMembers(t, vn, "glfg", 1, 20*time.Second)
		stop()
		select {
		case r := <-done:
			if r.err == nil || !strings.Contains(r.out, "ended its proxy member") {
				t.Fatalf("run after the gateway ended: %v\n%s", r.err, r.out)
			}
		case <-time.After(20 * time.Second):
			t.Fatal("the foreground run still runs after the gateway ended its member")
		}
		if rec := liveRecord(t, storeDir, "glfg"); rec.Status != "stopped" || rec.ExitCode == nil || *rec.ExitCode != 125 {
			t.Errorf("record: status %s, exit %v; want stopped with 125", rec.Status, rec.ExitCode)
		}
	})

	t.Run("detached", func(t *testing.T) {
		sock, stop := proxyTestGateway(t, vn)
		out, err := liveHull(t, storeDir, "run", "-d", "--isolation", "process", "--name", "gldt", "--gateway-sock", sock,
			ref, "sleep:300")
		t.Cleanup(func() { _, _ = liveHull(t, storeDir, "rm", "--force", "gldt") })
		if err != nil {
			t.Fatalf("run: %v\n%s", err, out)
		}
		awaitProxyMembers(t, vn, "gldt", 1, 20*time.Second)
		liveWaitStatus(t, storeDir, "gldt", "running", 10*time.Second)
		stop()
		rec := liveWaitStatus(t, storeDir, "gldt", "stopped", 20*time.Second)
		if rec.ExitCode == nil || *rec.ExitCode != 125 {
			t.Errorf("recorded exit %v, want 125", rec.ExitCode)
		}
		if logs, _ := liveHull(t, storeDir, "logs", "gldt"); !strings.Contains(logs, "ended the instance's proxy member") {
			t.Errorf("the log does not say why the instance stopped:\n%s", logs)
		}
	})
}
