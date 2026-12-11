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
	"strings"
	"testing"

	"github.com/opencontainers/runtime-spec/specs-go"
	"github.com/urunc-dev/urunc/pkg/unikontainers/hypervisors"
)

var testRlimits = []specs.POSIXRlimit{{Type: "RLIMIT_NOFILE", Soft: 65536, Hard: 65536}}

// TestContainerBootUrunitConfig tests the generation of the /urunit.conf
// content for a container boot, including resource limits.
func TestContainerBootUrunitConfig(t *testing.T) {
	if got := containerBootUrunitConfig(nil); got != "" {
		t.Errorf("containerBootUrunitConfig(nil) = %q, want none", got)
	}
	want := "UES\x00UEE\x00UCS\x00UID:0\x00GID:0\x00WD:/\x00" +
		"RLIMIT:RLIMIT_NOFILE:65536:65536\x00UCE\x00UBS\x00UBE\x00"
	if got := containerBootUrunitConfig(testRlimits); got != want {
		t.Errorf("containerBootUrunitConfig = %q, want %q", got, want)
	}
}

// TestCheckMaxOpenFiles tests the behavior of checkMaxOpenFiles with different
// backends and values, ensuring that it only allows the option on the hvi backend.
func TestCheckMaxOpenFiles(t *testing.T) {
	if err := checkMaxOpenFiles(hypervisors.VzVmm, 0); err != nil {
		t.Errorf("unset on vz: %v", err)
	}
	if err := checkMaxOpenFiles(hypervisors.HviVmm, 65536); err != nil {
		t.Errorf("hvi: %v", err)
	}
	err := checkMaxOpenFiles(hypervisors.VzVmm, 65536)
	if err == nil || !strings.Contains(err.Error(), "hvi backend only") {
		t.Errorf("vz: %v, want a refusal", err)
	}
}

// TestCheckInitrdRlimits tests the behavior of checkInitrdRlimits with various
// bundle.json scenarios, including capable, old, local, and broken bundles.
func TestCheckInitrdRlimits(t *testing.T) {
	write := func(t *testing.T, bundleJSON string) string {
		t.Helper()
		dir := t.TempDir()
		if bundleJSON != "" {
			if err := os.WriteFile(filepath.Join(dir, "bundle.json"), []byte(bundleJSON), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return filepath.Join(dir, "container-initrd")
	}

	capable := write(t, `{"version":"0.3.0","capabilities":["rlimits"]}`)
	if err := checkInitrdRlimits(capable, testRlimits); err != nil {
		t.Errorf("capable bundle: %v", err)
	}

	old := write(t, `{"version":"0.2.2"}`)
	err := checkInitrdRlimits(old, testRlimits)
	if err == nil || !strings.Contains(err.Error(), "predate resource limits") ||
		!strings.Contains(err.Error(), "0.2.2") {
		t.Errorf("old bundle: %v, want a refusal naming its version", err)
	}
	if err := checkInitrdRlimits(old, nil); err != nil {
		t.Errorf("old bundle without --ulimit: %v", err)
	}

	local := write(t, "")
	if err := checkInitrdRlimits(local, testRlimits); err != nil {
		t.Errorf("local build: %v, want a warning only", err)
	}

	broken := write(t, `{`)
	if err := checkInitrdRlimits(broken, testRlimits); err == nil {
		t.Error("unreadable bundle.json: want an error")
	}
}
