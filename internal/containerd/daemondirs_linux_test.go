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
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fakeDaemon writes /proc/<pid>/cmdline under a /proc of the test's own.
func fakeDaemon(t *testing.T, pid string, args ...string) {
	t.Helper()
	old := procRoot
	t.Cleanup(func() { procRoot = old })
	procRoot = t.TempDir()
	dir := filepath.Join(procRoot, pid)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cmdline"), []byte(strings.Join(args, "\x00")+"\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The state directory comes from the daemon's --state, else from the
// top-level state of its --config file.
func TestDaemonStateDir(t *testing.T) {
	config := filepath.Join(t.TempDir(), "config.toml")
	err := os.WriteFile(config, []byte("version = 3\nroot = \"/srv/ctr/root\"\nstate = \"/srv/ctr/state\"\n"+
		"[grpc]\n  address = \"/srv/ctr/sock\"\n  state = \"/not/this\"\n"), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"--state", []string{"containerd", "--state", "/x/state"}, "/x/state"},
		{"--state=", []string{"containerd", "--state=/y/state"}, "/y/state"},
		{"--config", []string{"containerd", "--config", config}, "/srv/ctr/state"},
		{"-c", []string{"containerd", "-c", config}, "/srv/ctr/state"},
		{"a config with no state", []string{"containerd", "--config", "/nonexistent.toml"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeDaemon(t, "4242", tc.args...)
			if got := daemonStateDir(4242); got != tc.want {
				t.Errorf("daemonStateDir = %q, want %q", got, tc.want)
			}
		})
	}
	if got := daemonStateDir(0); got != "" {
		t.Errorf("a daemon with no pid here: %q", got)
	}
}

func TestTopLevelString(t *testing.T) {
	data := []byte("# c\nroot = '/r'\nstate=\"/s\"\n[plugins]\nother = \"/o\"\n")
	for key, want := range map[string]string{"root": "/r", "state": "/s", "other": "", "none": ""} {
		if got := topLevelString(data, key); got != want {
			t.Errorf("topLevelString(%s) = %q, want %q", key, got, want)
		}
	}
}

// The test daemon of linuxtests.sh keeps its root and its state beside its
// socket, away from the defaults: DaemonDirs finds both.
func TestDaemonDirsLive(t *testing.T) {
	c := instancesClient(t)
	dirs, err := DaemonDirs(context.Background(), c)
	if err != nil {
		t.Fatalf("DaemonDirs: %v", err)
	}
	t.Logf("daemon dirs: %q", dirs)
	for _, want := range []string{defaultDaemonRoot, defaultDaemonState} {
		if !slices.Contains(dirs, want) {
			t.Errorf("dirs %q leave out the default %s", dirs, want)
		}
	}
	addr := os.Getenv("HULL_TEST_CONTAINERD_ADDRESS")
	if addr == "" {
		return
	}
	base := filepath.Dir(addr)
	for _, want := range []string{filepath.Join(base, "root"), filepath.Join(base, "state")} {
		if _, err := os.Stat(want); err != nil {
			continue
		}
		if !slices.Contains(dirs, want) {
			t.Errorf("dirs %q leave out the daemon's %s", dirs, want)
		}
	}
}
