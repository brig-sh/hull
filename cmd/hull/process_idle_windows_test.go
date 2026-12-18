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

//go:build windows

package main

import (
	"slices"
	"strings"
	"testing"

	v1 "github.com/google/go-containerregistry/pkg/v1"
)

// An idle run runs no command: nothing of the image's entrypoint and cmd,
// or of the run's arguments, reaches hull's init, which then idles.
func TestImageCommandIdleWindows(t *testing.T) {
	cfg := v1.Config{Entrypoint: []string{`C:\probe\probe.exe`}, Cmd: []string{"exit:3"}}
	if got, want := imageCommand(cfg, nil, false), []string{`C:\probe\probe.exe`, "exit:3"}; !slices.Equal(got, want) {
		t.Errorf("imageCommand = %q, want %q", got, want)
	}
	if got, want := imageCommand(cfg, []string{"sleep:1"}, false),
		[]string{`C:\probe\probe.exe`, "sleep:1"}; !slices.Equal(got, want) {
		t.Errorf("imageCommand with args = %q, want %q", got, want)
	}
	for _, args := range [][]string{nil, {"sleep:1"}} {
		if got := imageCommand(cfg, args, true); len(got) != 0 {
			t.Errorf("idle imageCommand(%q) = %q, want none", args, got)
		}
	}
	exe := `D:\s\instances\a\bin\hull.exe`
	if got, want := initCommand(exe, imageCommand(cfg, nil, true)), []string{exe, "__init"}; !slices.Equal(got, want) {
		t.Errorf("idle init argv = %q, want %q", got, want)
	}
}

// --idle is refused without process isolation, with a command, with
// arguments for an --exec-host binary and with --init none, and taken with
// --init auto and hull, and with an --exec-host binary and nothing after it.
func TestProcessRunIdleFlagsWindows(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--idle", "img"}, "--idle needs --isolation process"},
		{[]string{"--isolation", "process", "--idle", "img", "exit:3"},
			"--idle runs no command, and the run gives one after the image: exit:3"},
		{[]string{"--isolation", "process", "--idle", "--exec-host", `C:\tools\t.exe`, "img"},
			"--idle runs no command, and the run gives the --exec-host binary arguments: img"},
		{[]string{"--isolation", "process", "--idle", "--init", "none", "img"}, "--idle needs hull's init"},
		{[]string{"--isolation", "process", "--idle", "--init", "urunit", "img"}, "--init urunit"},
	} {
		if _, err := runFlagCheck(t, tc.args...); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("run %q: %v, want an error with %q", tc.args, err, tc.want)
		}
	}
	for _, args := range [][]string{
		{"--isolation", "process", "--idle", "--init", "auto", "img"},
		{"--isolation", "process", "--idle", "--init", "hull", "img"},
		{"--isolation", "process", "--idle", "--exec-host", `C:\tools\t.exe`},
	} {
		if mode, err := runFlagCheck(t, args...); err != nil || mode != initHull {
			t.Errorf("run %q: init %q, %v; want hull's", args, mode, err)
		}
	}
}
