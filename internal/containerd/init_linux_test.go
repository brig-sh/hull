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
	"reflect"
	"slices"
	"testing"

	specs "github.com/opencontainers/runtime-spec/specs-go"
)

func TestInitArgs(t *testing.T) {
	cmd := []string{"/bin/sh", "-c", "exit 7"}
	for _, tc := range []struct {
		name    string
		spec    *InitSpec
		command []string
		want    []string
		bad     bool
	}{
		{name: "no init", command: cmd, want: cmd},
		{name: "no init, no command", bad: true},
		{name: "none", spec: &InitSpec{Mode: InitNone}, command: cmd, want: cmd},
		{name: "none, no command", spec: &InitSpec{Mode: InitNone}, bad: true},
		{name: "hull", spec: &InitSpec{Mode: InitHull, Binary: "/usr/bin/hull"}, command: cmd,
			want: []string{InitPath, "__init", "--", "/bin/sh", "-c", "exit 7"}},
		{name: "hull, no command", spec: &InitSpec{Mode: InitHull, Binary: "/usr/bin/hull"},
			want: []string{InitPath, "__init"}},
		{name: "hull with a status", spec: &InitSpec{Mode: InitHull, Binary: "/usr/bin/hull", Status: "/s/status"},
			command: cmd, want: []string{InitPath, "__init", "--status", InitStatusPath, "--", "/bin/sh", "-c", "exit 7"}},
		{name: "hull with a status, no command",
			spec: &InitSpec{Mode: InitHull, Binary: "/usr/bin/hull", Status: "/s/status"},
			want: []string{InitPath, "__init", "--status", InitStatusPath}},
		{name: "urunit", spec: &InitSpec{Mode: InitURunit}, command: cmd,
			want: []string{URunitPath, "/bin/sh", "-c", "exit 7"}},
		{name: "urunit, no command", spec: &InitSpec{Mode: InitURunit}, bad: true},
		{name: "unknown", spec: &InitSpec{Mode: "tini"}, command: cmd, bad: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := slices.Clone(tc.command)
			got, err := initArgs(tc.spec, tc.command)
			if tc.bad {
				if err == nil {
					t.Fatalf("initArgs = %q, want an error", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("initArgs = %q, want %q", got, tc.want)
			}
			if !slices.Equal(tc.command, before) {
				t.Errorf("initArgs changed its command to %q", tc.command)
			}
		})
	}
}

func TestInitMounts(t *testing.T) {
	for _, spec := range []*InitSpec{nil, {Mode: InitNone}, {Mode: InitURunit}} {
		if got := initMounts(spec); got != nil {
			t.Errorf("initMounts(%+v) = %+v, want none", spec, got)
		}
	}
	got := initMounts(&InitSpec{Mode: InitHull, Binary: "/usr/local/bin/hull"})
	want := []specs.Mount{{
		Destination: InitPath,
		Type:        "bind",
		Source:      "/usr/local/bin/hull",
		Options:     []string{"bind", "ro", "rprivate", "nosuid"},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("initMounts(hull) = %+v, want %+v", got, want)
	}
	got = initMounts(&InitSpec{Mode: InitHull, Binary: "/usr/local/bin/hull", Status: "/s/status"})
	want = append(want, specs.Mount{
		Destination: InitStatusPath,
		Type:        "bind",
		Source:      "/s/status",
		Options:     []string{"bind", "rprivate", "nosuid", "nodev", "noexec"},
	})
	if !reflect.DeepEqual(got, want) {
		t.Errorf("initMounts(hull with a status) = %+v, want %+v", got, want)
	}
}
