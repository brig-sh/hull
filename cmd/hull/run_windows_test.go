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
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func runApp(t *testing.T, argv ...string) error {
	t.Helper()
	full := append([]string{"hull", "--store-dir", t.TempDir()}, argv...)
	return newApp().Run(context.Background(), full)
}

// Every run flag this build does not have fails with its name, before
// anything is created or pulled.
func TestRunRefusesWhatIsNotPortedByName(t *testing.T) {
	cases := []struct {
		argv []string
		want string
	}{
		{[]string{"run", "-d", "--name", "x", "--hypervisor", "qemu", "alpine"}, "hull run --hypervisor qemu is not ported"},
		{[]string{"run", "--gui", "alpine"}, "hull run --gui is not ported"},
		{[]string{"run", "--rosetta", "alpine"}, "hull run --rosetta is not ported"},
		{[]string{"run", "--shared-dir-fd", "3:/w", "alpine"}, "hull run --shared-dir-fd is not ported"},
		{[]string{"run", "--no-boot-assets", "alpine"}, "--no-boot-assets"},
		{[]string{"run", "--env-fd", "3", "alpine"}, "--env-fd is not ported"},
		{[]string{"run", "--isolation", "process", "--net", "shared", "alpine"}, "--net shared: a process instance"},
		{[]string{"run", "--isolation", "process", "--mem", "512", "alpine"}, "--mem: a process instance on Windows"},
		{[]string{"run", "--isolation", "process", "--gateway-sock", "x", "--gateway-cidr", "10.87.0.10/24", "alpine"},
			"--gateway-cidr: a process instance has no network device"},
		{[]string{"run", "--isolation", "process", "--init", "urunit", "alpine"}, "--init urunit"},
		{[]string{"run", "--init", "hull", "alpine"}, "--init needs --isolation process"},
		{[]string{"run", "--isolation", "process", "--platform", "linux/amd64", "alpine"}, "--platform linux/amd64"},
		{[]string{"run", "--exec-host", `C:\x.exe`}, "--exec-host needs --isolation process"},
		{[]string{"run", "-v", `C:\w`, "alpine"}, "--volume needs --isolation process"},
		{[]string{"run", "--isolation", "container", "alpine"}, "container"},
		{[]string{"run", "--hostname", "a.b", "alpine"}, `--hostname "a.b"`},
		{[]string{"run", "--annotation", "com.urunc.unikernel.bootKernel=x", "alpine"}, "must be set together"},
		{[]string{"run", "--annotation", "com.urunc.unikernel.bootInitrd=x", "alpine"}, "must be set together"},
	}
	for _, tc := range cases {
		err := runApp(t, tc.argv...)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: error %v, want one containing %q", tc.argv, err, tc.want)
		}
	}
}

// A store root with a comma cannot hold a disk hvi takes, and the error
// says it is the store, naming it.
func TestCheckStoreForHviNamesAStoreWithAComma(t *testing.T) {
	root := filepath.Join(t.TempDir(), "a,b", "store")
	err := checkStoreForHvi(root)
	if err == nil || !strings.Contains(err.Error(), root) || !strings.Contains(err.Error(), "--store-dir") {
		t.Fatalf("checkStoreForHvi(%s) = %v, want an error naming the store and --store-dir", root, err)
	}
	if err := checkStoreForHvi(filepath.Join(t.TempDir(), "store")); err != nil {
		t.Fatalf("a store with no comma was refused: %v", err)
	}
}

func TestRunRefusesALocalBundleDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := runApp(t, "run", dir)
	if err == nil || !strings.Contains(err.Error(), "local bundle directory") ||
		!strings.Contains(err.Error(), "not ported") {
		t.Fatalf("error %v, want one naming the local bundle directory as not ported", err)
	}
}

func TestRunNeedsHviToExist(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "no-such-hvi.exe")
	t.Setenv(hviEnv, missing)
	err := runApp(t, "run", "alpine")
	if err == nil || !strings.Contains(err.Error(), hviEnv) || !strings.Contains(err.Error(), missing) {
		t.Fatalf("error %v, want one naming %s and %s", err, hviEnv, missing)
	}
}

func TestHviPath(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "hvi.exe")
	if err := os.WriteFile(exe, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(hviEnv, exe)
	got, err := hviPath()
	if err != nil || got != exe {
		t.Fatalf("hviPath = %q, %v; want %q", got, err, exe)
	}
	t.Setenv(hviEnv, dir)
	if _, err := hviPath(); err == nil || !strings.Contains(err.Error(), "directory") {
		t.Fatalf("a directory was accepted: %v", err)
	}
	renamed := filepath.Join(dir, "hvi-dev.exe")
	if err := os.WriteFile(renamed, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(hviEnv, renamed)
	if _, err := hviPath(); err == nil || !strings.Contains(err.Error(), vmmImageName) {
		t.Fatalf("a file not named hvi.exe was accepted: %v", err)
	}
}

func TestTSCKHz(t *testing.T) {
	saved := tscLoader
	t.Cleanup(func() { tscLoader = saved })

	t.Setenv(tscKHzEnv, "")
	tscLoader = func() (uint64, error) { return 3993597, nil }
	if khz, err := tscKHz(); err != nil || khz != 3993597 {
		t.Fatalf("tscKHz = %d, %v; want 3993597", khz, err)
	}

	for name, loader := range map[string]func() (uint64, error){
		"the DLL is missing": func() (uint64, error) { return 0, errors.New("load WinHvPlatform.dll: not found") },
		"the frequency is 0": func() (uint64, error) { return 0, nil },
	} {
		tscLoader = loader
		_, err := tscKHz()
		if err == nil {
			t.Fatalf("%s: no error", name)
		}
		for _, want := range []string{"HypervisorPlatform", tscKHzEnv} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: error %q does not name %q", name, err, want)
			}
		}

		// The override wins over a loader that cannot answer.
		t.Setenv(tscKHzEnv, "2500000")
		if khz, err := tscKHz(); err != nil || khz != 2500000 {
			t.Errorf("%s: with %s set tscKHz = %d, %v; want 2500000", name, tscKHzEnv, khz, err)
		}
		t.Setenv(tscKHzEnv, "")
	}

	for _, bad := range []string{"fast", "0", "-5", "1.5"} {
		t.Setenv(tscKHzEnv, bad)
		if _, err := tscKHz(); err == nil || !strings.Contains(err.Error(), tscKHzEnv) {
			t.Errorf("%s=%q: error %v, want one naming the variable", tscKHzEnv, bad, err)
		}
	}
}

// The real loader on this machine: the value hvi prints at start as
// "[hvi] TSC <n> kHz (ProcessorClockFrequency)".
func TestTSCKHzFromThePlatform(t *testing.T) {
	t.Setenv(tscKHzEnv, "")
	khz, err := whpProcessorClockKHz()
	if err != nil {
		t.Skipf("no Windows Hypervisor Platform here: %v", err)
	}
	t.Logf("WHvGetCapability(ProcessorClockFrequency) = %d kHz", khz)
	if khz < 100000 || khz > 10000000 {
		t.Fatalf("%d kHz is not a plausible processor clock", khz)
	}
}
