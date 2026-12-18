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
	"context"
	"strings"
	"testing"
)

// notPortedCases are the commands and flags the Windows build registers
// but does not have yet, each with the name its error must carry.
var notPortedCases = []struct {
	argv []string
	name string
}{
	{[]string{"run", "alpine"}, "hull run"},
	{[]string{"run", "-d", "--name", "x", "alpine"}, "hull run"},
	{[]string{"run", "--shared-dir-fd", "3:/w", "alpine"}, "hull run --shared-dir-fd"},
	{[]string{"run", "--gui", "alpine"}, "hull run --gui"},
	{[]string{"run", "--gui-title", "t", "alpine"}, "hull run --gui-title"},
	{[]string{"run", "--rosetta", "alpine"}, "hull run --rosetta"},
	{[]string{"run", "--qemu-path", "q", "alpine"}, "hull run --qemu-path"},
	{[]string{"run", "--rootfs-type", "block", "alpine"}, "hull run --rootfs-type"},
	{[]string{"run", "--hypervisor", "qemu", "alpine"}, "hull run --hypervisor qemu"},
	{[]string{"exec", "x", "sh"}, "hull exec"},
	{[]string{"exec", "-t", "x", "sh"}, "hull exec"},
	{[]string{"pull", "alpine"}, "building the image root filesystem"},
	{[]string{"checkpoint", "x"}, "hull checkpoint"},
	{[]string{"restore", "x"}, "hull restore"},
	{[]string{"prune"}, "hull prune"},
	{[]string{"store", "status"}, "hull store"},
	{[]string{"compose", "up"}, "hull compose"},
	{[]string{"network-gateway", "--socket", "x"}, "hull network-gateway"},
	{[]string{"telemetry", "status"}, "hull telemetry"},
	{[]string{"--dnt", "version"}, "telemetry (--dnt)"},
	{[]string{"--unattended", "version"}, "telemetry (--unattended)"},
}

func TestWindowsStubsNameWhatIsNotPorted(t *testing.T) {
	for _, tc := range notPortedCases {
		argv := append([]string{"hull", "--store-dir", t.TempDir()}, tc.argv...)
		err := newApp().Run(context.Background(), argv)
		if err == nil {
			t.Errorf("%v: no error, want %q not ported", tc.argv, tc.name)
			continue
		}
		want := tc.name + " is not ported to Windows yet"
		if err.Error() != want {
			t.Errorf("%v: error %q, want %q", tc.argv, err, want)
		}
	}
}

// Every command of the macOS build is registered, ported or not, so a
// Windows user is told which one is missing rather than that it is unknown.
func TestWindowsRegistersTheMacOSCommands(t *testing.T) {
	app := newApp()
	for _, name := range []string{
		"pull", "run", "exec", "ps", "stop", "checkpoint", "restore", "rm", "logs",
		"inspect", "images", "rmi", "prune", "assets", "store", "compose",
		"network-gateway", "telemetry", "version",
	} {
		if app.Command(name) == nil {
			t.Errorf("%s is not registered", name)
		}
	}
}

func TestErrNotPortedNamesTheFeature(t *testing.T) {
	err := errNotPorted("hull frob")
	if !strings.Contains(err.Error(), "hull frob") || !strings.Contains(err.Error(), "not ported to Windows") {
		t.Fatalf("errNotPorted = %q", err)
	}
}
