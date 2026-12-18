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
	"runtime"
	"strings"
	"testing"

	v1 "github.com/google/go-containerregistry/pkg/v1"
)

// A detached run of an image whose command is missing fails, and starts
// nothing, rather than reporting an instance that exits 127 at once.
func TestProcessRunMissingCommandFails(t *testing.T) {
	storeDir := processStoreDir(t)
	fake := fakeSandboxExec(t, "")
	ref := serveProcessImages(t, false, processTestImage{
		OS: "darwin", Arch: runtime.GOARCH,
		Files:  map[string]string{"/bin/app": "#!/bin/sh\n"},
		Config: v1.Config{Cmd: []string{"/bin/app"}, Env: []string{"PATH=/bin"}},
	})
	wantRefusedRun(t, storeDir, fake, "rootfs/bin/nope: no such file",
		"run", "--isolation", "process", "--detach", "--name", "nocmd", ref, "/bin/nope")
	wantRefusedRun(t, storeDir, fake, "command nope-on-path: not found",
		"run", "--isolation", "process", "--detach", "--name", "nocmd2", ref, "nope-on-path")
}

// A command that cannot start fails the run before the process starts, as
// it does on Linux and Windows.
func TestCheckSandboxCommand(t *testing.T) {
	dir := t.TempDir()
	tool := filepath.Join(dir, "bin", "tool")
	plain := filepath.Join(dir, "bin", "plain")
	if err := os.MkdirAll(filepath.Dir(tool), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tool, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plain, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	env := []string{"HOME=/h", "PATH=" + filepath.Join(dir, "bin") + ":/usr/bin"}
	for _, tc := range []struct {
		name string
		cmd  []string
		bad  string
	}{
		{"no command", nil, ""},
		{"on the PATH", []string{"tool", "a"}, ""},
		{"on the host's part of the PATH", []string{"true"}, ""},
		{"an absolute path", []string{tool}, ""},
		{"relative to the directory", []string{"bin/tool"}, ""},
		{"not on the PATH", []string{"no-such-tool"}, "not found on the instance's PATH"},
		{"no such path", []string{filepath.Join(dir, "missing")}, "no such file"},
		{"not executable", []string{plain}, "not executable"},
		{"not executable on the PATH", []string{"plain"}, "not found on the instance's PATH"},
		{"a directory", []string{filepath.Join(dir, "bin")}, "is a directory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkSandboxCommand(tc.cmd, env, dir)
			switch {
			case tc.bad == "" && err != nil:
				t.Fatalf("checkSandboxCommand(%q) = %v, want nil", tc.cmd, err)
			case tc.bad != "" && (err == nil || !strings.Contains(err.Error(), tc.bad)):
				t.Fatalf("checkSandboxCommand(%q) = %v, want %q", tc.cmd, err, tc.bad)
			}
		})
	}
}
