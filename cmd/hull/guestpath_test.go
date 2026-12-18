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

package main

import (
	"strings"
	"testing"
)

// A guest path is a Linux path whatever the host. Cleaned as a host path on
// Windows, "/" would become a backslash, and the check that refuses a share
// over the guest's root, and the one that refuses two shares at one mount
// point, would pass everything. These run on every OS for that reason.

func TestValidateGuestPathRefusesTheRoot(t *testing.T) {
	for _, p := range []string{"/", "//", "/a/..", "/./", "/a/../.."} {
		err := validateGuestPath(p)
		if err == nil {
			t.Errorf("validateGuestPath(%q) = nil, want the guest root refused", p)
			continue
		}
		if !strings.Contains(err.Error(), "guest's root") {
			t.Errorf("validateGuestPath(%q) = %v, want the guest root named", p, err)
		}
	}
	for _, p := range []string{"/w", "/a/b", "/a/../b"} {
		if err := validateGuestPath(p); err != nil {
			t.Errorf("validateGuestPath(%q) = %v, want nil", p, err)
		}
	}
	if err := validateGuestPath(`\w`); err == nil {
		t.Error(`validateGuestPath("\\w") = nil, want a relative path refused`)
	}
}

func TestClaimGuestPathComparesCleanGuestPaths(t *testing.T) {
	taken := map[string]bool{}
	if err := claimGuestPath(taken, "/a/../b"); err != nil {
		t.Fatalf("first claim: %v", err)
	}
	err := claimGuestPath(taken, "/b/")
	if err == nil {
		t.Fatal(`claimGuestPath("/b/") after "/a/../b" = nil, want a duplicate`)
	}
	if msg := err.Error(); !strings.Contains(msg, "guest path /b ") || strings.Contains(msg, `\`) {
		t.Errorf("duplicate error %q, want the guest path /b with forward slashes", msg)
	}
	if err := claimGuestPath(taken, "/b/c"); err != nil {
		t.Errorf("claimGuestPath(/b/c) = %v, want nil", err)
	}
	if !taken["/b"] || !taken["/b/c"] {
		t.Errorf("taken = %v, want /b and /b/c", taken)
	}
}
