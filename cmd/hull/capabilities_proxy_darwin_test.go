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
	"path/filepath"
	"testing"
)

// processInit says whether this hull's binary can run as the init, which it
// cannot from under a root the sandbox closes, such as the home. processProxy
// says the same: the init holds the proxy member, and a --gateway-sock run
// without it is refused.
func TestVersionCapabilitiesProcessProxyDarwin(t *testing.T) {
	prev := initExecutable
	t.Cleanup(func() { initExecutable = prev })
	for _, tc := range []struct {
		name string
		dir  string
		want bool
	}{
		{"outside every closed root", t.TempDir(), true},
		{"under the home", homeTempDir(t), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exe := filepath.Join(tc.dir, "hull")
			if err := os.WriteFile(exe, nil, 0o755); err != nil {
				t.Fatal(err)
			}
			initExecutable = func() (string, error) { return exe, nil }
			assertProcessProxyCaps(t, tc.want)
		})
	}
}
