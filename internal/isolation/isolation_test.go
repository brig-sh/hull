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

package isolation

import (
	"errors"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	for _, tc := range []struct {
		flag, want string
		ok         bool
	}{
		{"", MicroVM, true},
		{"microvm", MicroVM, true},
		{"process", Process, true},
		{"PROCESS", "", false},
		{"appcontainer", "", false},
		{"vm", "", false},
	} {
		got, err := Parse(tc.flag)
		if tc.ok {
			if err != nil || got != tc.want {
				t.Errorf("Parse(%q) = %q, %v; want %q", tc.flag, got, err, tc.want)
			}
			continue
		}
		if err == nil {
			t.Errorf("Parse(%q) = %q, want an error", tc.flag, got)
			continue
		}
		if !strings.Contains(err.Error(), "--isolation") || !strings.Contains(err.Error(), "want microvm or process") {
			t.Errorf("Parse(%q): %v", tc.flag, err)
		}
	}
}

func TestOfRecord(t *testing.T) {
	for recorded, want := range map[string]string{"": MicroVM, "microvm": MicroVM, "process": Process} {
		got, err := OfRecord(recorded)
		if err != nil || got != want {
			t.Errorf("OfRecord(%q) = %q, %v; want %q", recorded, got, err, want)
		}
	}
	_, err := OfRecord("appcontainer")
	if !errors.Is(err, ErrUnknown) {
		t.Fatalf("OfRecord(appcontainer) = %v, want ErrUnknown", err)
	}
	if !strings.Contains(err.Error(), `"appcontainer"`) || !strings.Contains(err.Error(), "newer hull") {
		t.Errorf("OfRecord(appcontainer): %v", err)
	}
}

func TestBoundaryOf(t *testing.T) {
	for _, goos := range []string{"darwin", "linux", "windows"} {
		vm := BoundaryOf(MicroVM, goos)
		if vm.Type != "microVM" || vm.SharedKernel || vm.Mechanism != "a guest kernel under a hypervisor" || vm.Note != "" {
			t.Errorf("%s microvm: %+v", goos, vm)
		}
		p := BoundaryOf(Process, goos)
		if p.Type != "process" || !p.SharedKernel || !strings.Contains(p.Note, "shares the host kernel") {
			t.Errorf("%s process: %+v", goos, p)
		}
	}
	if m := BoundaryOf(Process, "darwin").Mechanism; m != "a host process under Seatbelt (sandbox-exec)" {
		t.Errorf("darwin mechanism %q", m)
	}
	if m := BoundaryOf(Process, "linux").Mechanism; !strings.HasPrefix(m, "a host process under runc") ||
		!strings.Contains(m, "seccomp") || !strings.Contains(m, "AppArmor") {
		t.Errorf("linux mechanism %q", m)
	}
	if m := BoundaryOf(Process, "windows").Mechanism; !strings.Contains(m, "AppContainer") ||
		!strings.Contains(m, "job object") {
		t.Errorf("windows mechanism %q", m)
	}
	if b := BoundaryOf("appcontainer", "darwin"); b != (Boundary{}) {
		t.Errorf("unknown isolation: %+v", b)
	}
}
