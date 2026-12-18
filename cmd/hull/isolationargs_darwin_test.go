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
	"slices"
	"strings"
	"testing"
)

func TestParseVolumeSpec(t *testing.T) {
	for _, tc := range []struct {
		spec string
		host string
		ro   bool
	}{
		{"/p", "/p", false},
		{"/p:ro", "/p", true},
		{"/p:rw", "/p", false},
		{"/p:/p", "/p", false},
		{"/p:/p:ro", "/p", true},
		{"/p:/p:rw", "/p", false},
		{"/p/:/p", "/p", false},
	} {
		host, ro, err := parseVolumeSpec(tc.spec)
		if err != nil || host != tc.host || ro != tc.ro {
			t.Errorf("parseVolumeSpec(%q) = %q, %v, %v; want %q, %v", tc.spec, host, ro, err, tc.host, tc.ro)
		}
	}
	for _, tc := range []struct{ spec, want string }{
		{"", "must be absolute"},
		{"p", "must be absolute"},
		{"rel/p:ro", "must be absolute"},
		{"/p:/q", "has no chroot"},
		{"/p:/q:ro", "has no chroot"},
		{"/p:RO", `unknown mode "RO"`},
		{"/p:z", `unknown mode "z"`},
		{"/p:/p:z", `unknown mode "z"`},
		{"/p:/p:ro:x", "want /path"},
	} {
		_, _, err := parseVolumeSpec(tc.spec)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("parseVolumeSpec(%q): %v, want %q", tc.spec, err, tc.want)
		}
	}
	_, _, err := parseVolumeSpec("/p:/q")
	if err == nil || err.Error() != "-v /p:/q: process isolation has no chroot, so a volume keeps its host path; "+
		"write -v /path or -v /path:/path" {
		t.Errorf("destination refusal: %v", err)
	}
}

func TestProcessFlagNames(t *testing.T) {
	if got := allowLoopbackPortFlag().Names(); !slices.Equal(got, []string{"allow-loopback-port"}) {
		t.Errorf("allow-loopback-port names %q", got)
	}
	if got := volumeFlag().Names(); !slices.Equal(got, []string{"volume", "v"}) {
		t.Errorf("volume names %q", got)
	}
	if got := isolationFlag().Names(); !slices.Equal(got, []string{"isolation"}) {
		t.Errorf("isolation names %q", got)
	}
	if got := execHostFlag().Names(); !slices.Equal(got, []string{"exec-host"}) {
		t.Errorf("exec-host names %q", got)
	}
	want := "hull checkpoint runs only microVM instances; this instance was run with --isolation process"
	if err := refusesProcess("checkpoint"); err == nil || err.Error() != want {
		t.Errorf("refusesProcess: %v", err)
	}
}
