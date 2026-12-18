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

// The Windows share syntax is parsed by a pure function so that its table
// runs on every OS the repository is built and tested on.

func TestSplitWindowsShareSpecTable(t *testing.T) {
	ok := []struct {
		spec, host, guest string
		ro                bool
	}{
		{`C:\work:/w`, `C:\work`, "/w", false},
		{`C:/work:/w`, `C:/work`, "/w", false},
		{`C:/work:/w:ro`, `C:/work`, "/w", true},
		{`D:\a b\c:/mnt/x:rw`, `D:\a b\c`, "/mnt/x", false},
		{`.\rel:/w`, `.\rel`, "/w", false},
		{`.\a:/w`, `.\a`, "/w", false},
		{`\\srv\share\dir:/w:ro`, `\\srv\share\dir`, "/w", true},
		{`~\proj:/src`, `~\proj`, "/src", false},
	}
	for _, tc := range ok {
		host, guest, ro, err := splitWindowsShareSpec("shared-dir", tc.spec)
		if err != nil || host != tc.host || guest != tc.guest || ro != tc.ro {
			t.Errorf("splitWindowsShareSpec(%q) = %q, %q, %v, %v; want %q, %q, %v",
				tc.spec, host, guest, ro, err, tc.host, tc.guest, tc.ro)
		}
	}

	bad := []struct{ spec, want string }{
		{`C:/work`, "no guest path"},
		{`C:\work`, "no guest path"},
		{`a:/w`, "no guest path"},
		{`C:\work:ro`, "no guest path"},
		{`.\rel`, "no guest path"},
		{`C:\x:/`, "guest's root"},
		{`C:\w:/a:/b`, "':'"},
		{`C:\w:/a:rx`, `mode "rx"`},
		{`C:\w:/a:`, `mode ""`},
		{`:/w`, "no host path"},
		{`C:\w:rel`, `mode "rel"`},
	}
	for _, tc := range bad {
		_, _, _, err := splitWindowsShareSpec("shared-dir", tc.spec)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("splitWindowsShareSpec(%q) = %v, want an error with %q", tc.spec, err, tc.want)
		}
	}
}

func TestSplitWindowsShareSpecNamesTheFormWithoutAGuestPath(t *testing.T) {
	_, _, _, err := splitWindowsShareSpec("shared-dir", `C:\work`)
	if err == nil || !strings.Contains(err.Error(), windowsShareForm) {
		t.Fatalf("error %v does not carry the expected form %s", err, windowsShareForm)
	}
}

func TestSplitWindowsShareSpecNamesTheFlag(t *testing.T) {
	_, _, _, err := splitWindowsShareSpec("shared-dir-fd", `C:\work`)
	if err == nil || !strings.Contains(err.Error(), "shared-dir-fd") {
		t.Fatalf("error %v does not name the flag", err)
	}
}
