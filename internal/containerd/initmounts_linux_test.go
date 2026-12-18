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

package containerd

import (
	"strings"
	"testing"

	specs "github.com/opencontainers/runtime-spec/specs-go"
)

// A read-write share that would hold the init's mount points is refused:
// runc would create them in the share's host directory.
func TestCheckInitMountPoints(t *testing.T) {
	hull := &InitSpec{Mode: InitHull, Binary: "/usr/local/bin/hull"}
	withStatus := &InitSpec{Mode: InitHull, Binary: "/usr/local/bin/hull", Status: "/run/s/fifo"}
	share := func(dest, mode string) specs.Mount {
		return specs.Mount{Source: "/home/alice/x", Destination: dest, Options: []string{"rbind", mode}}
	}
	for _, tc := range []struct {
		name  string
		spec  *InitSpec
		share specs.Mount
		bad   string
	}{
		{"rw at /dev", hull, share("/dev", "rw"), "would hold /dev/.hull-init"},
		{"rw at /dev/", hull, share("/dev/", "rw"), "would hold /dev/.hull-init"},
		{"rw at /", hull, share("/", "rw"), "would hold /dev/.hull-init"},
		{"rw at the init itself", hull, share("/dev/.hull-init", "rw"), "would hold /dev/.hull-init"},
		{"rw at the status", withStatus, share("/dev/.hull-init-status", "rw"), "would hold /dev/.hull-init-status"},
		{"rw at the status without one", hull, share("/dev/.hull-init-status", "rw"), ""},
		{"ro at /dev", hull, share("/dev", "ro"), ""},
		{"rw elsewhere", hull, share("/work", "rw"), ""},
		{"rw at /devices", hull, share("/devices", "rw"), ""},
		{"no init", &InitSpec{Mode: InitNone}, share("/dev", "rw"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkInitMountPoints(tc.spec, []specs.Mount{tc.share})
			switch {
			case tc.bad == "" && err != nil:
				t.Fatalf("%v, want it taken", err)
			case tc.bad != "" && (err == nil || !strings.Contains(err.Error(), tc.bad)):
				t.Fatalf("%v, want %q", err, tc.bad)
			}
		})
	}
}
