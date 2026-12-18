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
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/brig-sh/hull/internal/containerd"
)

// callerOfRun and probeUserns are stubbed so the key follows the probe and
// does not depend on the host's /etc/subuid.
func TestVersionCapabilitiesProcessUsernsLinux(t *testing.T) {
	oldCaller, oldProbe := callerOfRun, probeUserns
	t.Cleanup(func() { callerOfRun, probeUserns = oldCaller, oldProbe })
	callerOfRun = func() containerd.Caller { return containerd.Caller{UID: 1000, GID: 1000, Name: "u"} }
	for _, on := range []bool{true, false} {
		probeUserns = func(c containerd.Caller, _ []string) containerd.Userns {
			if c.UID != 1000 {
				t.Errorf("probe got caller uid %d, want 1000", c.UID)
			}
			return containerd.Userns{On: on}
		}
		if got := linuxRunCaps(); got.ProcessUserns != on {
			t.Errorf("processUserns = %v, want %v", got.ProcessUserns, on)
		}
	}
}

// processInit, and processIdle and processIdleExecHost with it, follows whether this hull is a
// static executable that can run as the init: a dynamically linked one
// cannot.
func TestVersionCapabilitiesProcessInitLinux(t *testing.T) {
	oldExe, oldCheck := initExecutable, initBinaryCheck
	t.Cleanup(func() { initExecutable, initBinaryCheck = oldExe, oldCheck })
	initExecutable = func() (string, error) { return "/usr/local/bin/hull", nil }
	for _, static := range []bool{true, false} {
		initBinaryCheck = func(path string) error {
			if path != "/usr/local/bin/hull" {
				t.Errorf("the check got %s, want the init's path", path)
			}
			if static {
				return nil
			}
			return errors.New("dynamically linked")
		}
		got := linuxRunCaps()
		if got.ProcessInit != static || got.ProcessIdle != static || got.ProcessIdleExecHost != static {
			t.Errorf("static %v: processInit = %v, processIdle = %v, processIdleExecHost = %v", static,
				got.ProcessInit, got.ProcessIdle, got.ProcessIdleExecHost)
		}
		if got.ProcessProxy {
			t.Error("processProxy is true on Linux")
		}
	}

	// The real check, on a binary that loads an interpreter.
	initBinaryCheck = oldCheck
	for _, p := range []string{"/bin/sh", "/usr/bin/env"} {
		if staticLinuxELF(p) == nil {
			continue
		}
		initExecutable = func() (string, error) { return p, nil }
		if linuxRunCaps().ProcessInit {
			t.Errorf("processInit is true for the dynamically linked %s", p)
		}
		return
	}
	t.Log("no dynamically linked binary to check against")
}

func linuxRunCaps() runCapabilities {
	return *capabilitiesOf(newApp()).Run
}

// hull run on Linux takes --isolation, so `hull version --json` says so, and
// a caller such as brig can ask for a process instance.
func TestVersionCapabilitiesIsolationLinux(t *testing.T) {
	out := captureVersionStdout(t, func() {
		err := newApp().Run(context.Background(), []string{"hull", "version", "--json"})
		if err != nil {
			t.Fatalf("hull version --json: %v", err)
		}
	})
	var got struct {
		Capabilities struct {
			Run *struct {
				Isolation     *bool `json:"isolation"`
				ProcessShares *bool `json:"processShares"`
			} `json:"run"`
		} `json:"capabilities"`
	}
	err := json.Unmarshal([]byte(out), &got)
	if err != nil {
		t.Fatalf("hull version --json printed %q: %v", out, err)
	}
	run := got.Capabilities.Run
	if run == nil || run.Isolation == nil || !*run.Isolation {
		t.Errorf("capabilities.run.isolation missing or false in %s", out)
	}
	if run != nil && (run.ProcessShares == nil || !*run.ProcessShares) {
		t.Errorf("capabilities.run.processShares missing or false in %s", out)
	}
}
