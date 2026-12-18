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

//go:build darwin || windows

package main

import (
	"context"
	"encoding/json"
	"testing"
)

// assertProcessProxyCaps checks the run capabilities of a platform whose
// process instances join a gateway as a proxy member. processProxy follows
// processInit: a run that cannot have hull's init cannot join. processIdle
// is processInit: only hull's init idles. processIdleExecHost is
// processIdle: every run that idles takes --exec-host.
func assertProcessProxyCaps(t *testing.T, wantInit bool) {
	t.Helper()
	out := captureVersionStdout(t, func() {
		err := newApp().Run(context.Background(), []string{"hull", "version", "--json"})
		if err != nil {
			t.Fatalf("hull version --json: %v", err)
		}
	})
	var got struct {
		Capabilities struct {
			Run *struct {
				ProcessInit   bool `json:"processInit"`
				ProcessIdle         bool `json:"processIdle"`
				ProcessIdleExecHost bool `json:"processIdleExecHost"`
				ProcessUserns       bool `json:"processUserns"`
				ProcessProxy        bool `json:"processProxy"`
			} `json:"run"`
		} `json:"capabilities"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("hull version --json printed %q: %v", out, err)
	}
	run := got.Capabilities.Run
	if run == nil {
		t.Fatalf("capabilities.run missing in %s", out)
	}
	if run.ProcessProxy != wantInit || run.ProcessInit != wantInit || run.ProcessUserns {
		t.Errorf("processProxy/processInit/processUserns = %v/%v/%v, want %v/%v/false in %s",
			run.ProcessProxy, run.ProcessInit, run.ProcessUserns, wantInit, wantInit, out)
	}
	if run.ProcessIdle != run.ProcessInit || run.ProcessIdleExecHost != run.ProcessIdle {
		t.Errorf("processIdle = %v, processIdleExecHost = %v, want processInit's %v in %s", run.ProcessIdle,
			run.ProcessIdleExecHost, run.ProcessInit, out)
	}
}
