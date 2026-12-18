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
	"context"
	"encoding/json"
	"testing"
)

// hull run on macOS takes --isolation, so `hull version --json` says so, and
// a caller such as brig can ask for a process instance.
func TestVersionCapabilitiesIsolationDarwin(t *testing.T) {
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
