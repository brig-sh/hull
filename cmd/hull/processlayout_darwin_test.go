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
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/brig-sh/hull/pkg/store"
)

func TestProcessLayoutPaths(t *testing.T) {
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := s.InstanceDir("web")
	for got, want := range map[string]string{
		processHomeDir(s, "web"):     dir + "/home",
		processTmpDir(s, "web"):      dir + "/tmp",
		processPidsDir(s, "web"):     dir + "/pids",
		processProfilePath(s, "web"): dir + "/profile.sb",
	} {
		if got != want {
			t.Errorf("got %s, want %s", got, want)
		}
	}
}

func TestSandboxArgv(t *testing.T) {
	old := sandboxExecPath
	sandboxExecPath = filepath.Join(t.TempDir(), "fake-sandbox-exec")
	t.Cleanup(func() { sandboxExecPath = old })

	got, err := sandboxArgv("/i/profile.sb", "/i/home", []string{"/r/bin/app", "--flag"})
	want := []string{sandboxExecPath, "-f", "/i/profile.sb", "/bin/sh", "-c", sandboxScript, "hull-process",
		"/i/home", "/r/bin/app", "--flag"}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("argv %q, %v\nwant %q", got, err, want)
	}
	if got, err := sandboxArgv("/p", "", []string{"true"}); err != nil || got[7] != "." {
		t.Fatalf("empty cwd: %q, %v", got, err)
	}
	// The sandbox shell's exec would take a command named -x for an option.
	for _, cmd := range [][]string{nil, {""}, {"-x"}, {"--", "true"}} {
		if got, err := sandboxArgv("/p", "", cmd); err == nil {
			t.Errorf("sandboxArgv(%q) = %q, want a refusal", cmd, got)
		}
	}
}

// The sandbox script runs under /bin/sh, which /var/select/sh may point at
// dash instead of bash. Under each it enters the directory, takes the
// environment from descriptor 3 and nothing of its own, runs the command with
// its arguments as given, and names a directory it cannot enter.
func TestSandboxScriptUnderEachShell(t *testing.T) {
	dir := t.TempDir()
	env := []string{
		"PATH=/usr/bin:/bin", "QUOTE=it's \"q\" $HOME `x` \\n", "MULTI=a\nb\n", "EMPTY=",
		"UID=4242", "LD_HULL_TEST=1", "IFS=:",
	}
	for _, shell := range []string{"/bin/bash", "/bin/dash", "/bin/sh"} {
		if _, err := os.Stat(shell); err != nil {
			t.Logf("%s: %v; skipped", shell, err)
			continue
		}
		run := func(dir string, cmd ...string) ([]byte, error) {
			t.Helper()
			f, err := sandboxEnvFile(t.TempDir(), env)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = f.Close() }()
			c := exec.Command(shell, append([]string{"-c", sandboxScript, "hull-process", dir}, cmd...)...)
			c.Env = sandboxLauncherEnv("/launcher/home", "/launcher/tmp")
			c.ExtraFiles = []*os.File{f}
			return c.CombinedOutput()
		}
		out, err := run(dir, "/bin/sh", "-c", `pwd; printf '%s|' "$@"`, "argv0", "a b", "-n", "--")
		want := dir + "\na b|-n|--|"
		if err != nil || string(out) != want {
			t.Errorf("%s: %q, %v; want %q", shell, out, err, want)
		}
		// The shell prints them, the way the command sees them.
		out, err = run(dir, "/bin/sh", "-c", `printf '%s\n' "Q=$QUOTE" "M=$MULTI" "E=${EMPTY-unset}" `+
			`"H=${HOME-unset}" "T=${TMPDIR-unset}" "L=${LANG-unset}" "D=$LD_HULL_TEST"; `+
			`[ -t 3 ] || ! : 2>/dev/null <&3 && echo fd3=closed`)
		for _, line := range []string{
			"Q=it's \"q\" $HOME `x` \\n", "M=a\nb\n", "E=", "H=unset", "T=unset", "L=unset",
			"D=1", "fd3=closed",
		} {
			if err != nil || !strings.Contains(string(out), line+"\n") {
				t.Errorf("%s: environment %q, %v; want the line %q", shell, out, err, line)
			}
		}
		// A shell takes no IFS from its environment, so env(1) shows the
		// one the command got; and nothing of the script's own names.
		out, err = run(dir, "/usr/bin/env")
		if err != nil || !strings.Contains("\n"+string(out), "\nIFS=:\n") || strings.Contains(string(out), "__hull") {
			t.Errorf("%s: env %q, %v; want IFS=: and none of the script's names", shell, out, err)
		}
		out, err = run(filepath.Join(dir, "missing"), "/usr/bin/true")
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != 125 || !strings.Contains(string(out), "hull: cannot enter") {
			t.Errorf("%s, missing directory: %q, %v; want status 125 and a sentence", shell, out, err)
		}
	}
}

func envMap(env []string) map[string]string {
	m := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		m[k] = v
	}
	return m
}

func TestSandboxEnvKeepsOnlyTheBase(t *testing.T) {
	host := []string{
		"PATH=/usr/bin:/bin", "TERM=xterm", "LANG=en_US.UTF-8", "LC_ALL=C", "HOME=/Users/me",
		"TMPDIR=/var/folders/x", "GH_TOKEN=secret", "AWS_SECRET_ACCESS_KEY=secret", "SSH_AUTH_SOCK=/tmp/s",
		"noequals",
	}
	env, err := sandboxEnv(host, "/i/home", "/i/tmp", "/r", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	m := envMap(env)
	for _, k := range []string{"GH_TOKEN", "AWS_SECRET_ACCESS_KEY", "SSH_AUTH_SOCK", "noequals"} {
		if _, ok := m[k]; ok {
			t.Errorf("%s reached the sandbox", k)
		}
	}
	for k, v := range map[string]string{
		"PATH": "/usr/bin:/bin", "TERM": "xterm", "LANG": "en_US.UTF-8", "LC_ALL": "C",
		"HOME": "/i/home", "TMPDIR": "/i/tmp",
	} {
		if m[k] != v {
			t.Errorf("%s=%q, want %q", k, m[k], v)
		}
	}
	if len(env) != len(m) {
		t.Errorf("a key appears twice: %q", env)
	}

	// The image's variables come after the base, with its PATH mapped and the
	// host's after it; extra wins over both.
	env, err = sandboxEnv(host, "/i/home", "/i/tmp", "/r",
		[]string{"PATH=/app/bin:/usr/local/bin", "GREETING=hi", "HOME=/root", "MODE=image"},
		[]string{"MODE=extra"})
	if err != nil {
		t.Fatal(err)
	}
	m = envMap(env)
	if m["PATH"] != "/r/app/bin:/r/usr/local/bin:/usr/bin:/bin" {
		t.Errorf("PATH=%q", m["PATH"])
	}
	if m["GREETING"] != "hi" || m["MODE"] != "extra" || m["HOME"] != "/root" {
		t.Errorf("image and extra: %v", m)
	}

	// HULL_LOOPBACK_ADDR is hull's: neither the image nor --env replaces it.
	env, err = sandboxEnv(host, "/i/home", "/i/tmp", "/r",
		[]string{"HULL_LOOPBACK_ADDR=10.0.0.1"}, []string{"HULL_LOOPBACK_ADDR=192.168.1.1"})
	if err != nil {
		t.Fatal(err)
	}
	if m = envMap(env); m["HULL_LOOPBACK_ADDR"] != "127.0.0.1" {
		t.Errorf("HULL_LOOPBACK_ADDR=%q, want 127.0.0.1", m["HULL_LOOPBACK_ADDR"])
	}
	if len(env) != len(m) {
		t.Errorf("a key appears twice: %q", env)
	}

	// Loader variables are the command's like any other: the environment is
	// set inside the sandbox, and the launcher never sees it.
	env, err = sandboxEnv(host, "/i/home", "/i/tmp", "/r",
		[]string{"DYLD_INSERT_LIBRARIES=/r/x.dylib", "LD_PRELOAD=x"}, []string{"DYLD_LIBRARY_PATH=/x"})
	if err != nil {
		t.Fatal(err)
	}
	m = envMap(env)
	for _, k := range []string{"DYLD_INSERT_LIBRARIES", "LD_PRELOAD", "DYLD_LIBRARY_PATH"} {
		if _, ok := m[k]; !ok {
			t.Errorf("%s did not reach the command's environment", k)
		}
	}
}

// A name sh cannot set is refused from --env, naming it, and left out of the
// image's environment.
func TestSandboxEnvRefusesANameTheShellCannotSet(t *testing.T) {
	for _, k := range []string{"MY-VAR", "1X", "A.B", "X Y"} {
		if _, err := sandboxEnv(nil, "/i/home", "/i/tmp", "", nil, []string{k + "=v"}); err == nil ||
			!strings.Contains(err.Error(), strconv.Quote(k)) {
			t.Errorf("--env %s=v: err = %v, want a refusal naming it", k, err)
		}
	}
	env, err := sandboxEnv(nil, "/i/home", "/i/tmp", "/r", []string{"MY-VAR=v", "OK_1=v"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	m := envMap(env)
	if _, ok := m["MY-VAR"]; ok || m["OK_1"] != "v" {
		t.Errorf("image environment %v; want MY-VAR left out and OK_1 kept", env)
	}
}

// sandbox-exec starts with hull's four variables and nothing else.
func TestSandboxLauncherEnvIsFixed(t *testing.T) {
	got := envMap(sandboxLauncherEnv("/i/home", "/i/tmp"))
	want := map[string]string{
		"PATH": sandboxLauncherPath, "HOME": "/i/home", "TMPDIR": "/i/tmp", "LANG": "en_US.UTF-8",
	}
	if len(got) != len(want) {
		t.Errorf("launcher environment %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s=%q, want %q", k, got[k], v)
		}
	}
}

// The environment file leaves no trace on disk.
func TestSandboxEnvFileIsUnlinked(t *testing.T) {
	dir := t.TempDir()
	f, err := sandboxEnvFile(dir, []string{"A=1"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("the environment file is on disk: %v", entries)
	}
	data, err := io.ReadAll(f)
	if err != nil || string(data) != "unset PATH HOME TMPDIR LANG\ncommand export A='1' 2>/dev/null\n" {
		t.Errorf("environment file %q, %v", data, err)
	}
	if _, err := sandboxEnvFile(dir, []string{"A-B=1"}); err == nil {
		t.Error("an entry whose name sh cannot set was written")
	}
}

func TestMapImagePath(t *testing.T) {
	for _, tc := range []struct{ p, want string }{
		{"/bin/sh", "/r/bin/sh"},
		{"/", "/r"},
		{"/app/../etc", "/r/etc"},
		{"app", "app"},
		{"", ""},
	} {
		if got := mapImagePath("/r", tc.p); got != tc.want {
			t.Errorf("mapImagePath(%q) = %q, want %q", tc.p, got, tc.want)
		}
	}
	if got := mapImagePathList("/r", "/a:b:/c"); got != "/r/a:b:/r/c" {
		t.Errorf("mapImagePathList = %q", got)
	}
}

func TestResolveImageCommand(t *testing.T) {
	rootfs := t.TempDir()
	got, err := resolveImageCommand(rootfs, []string{"/app/run.sh", "-x"}, false)
	if err != nil || !slices.Equal(got, []string{rootfs + "/app/run.sh", "-x"}) {
		t.Fatalf("absolute: %q, %v", got, err)
	}
	in := []string{"hello", "world"}
	got, err = resolveImageCommand(rootfs, in, false)
	if err != nil || !slices.Equal(got, in) {
		t.Fatalf("relative: %q, %v", got, err)
	}
	if _, err := resolveImageCommand(rootfs, nil, false); err == nil || !strings.Contains(err.Error(), "no entrypoint or cmd") {
		t.Fatalf("empty: %v", err)
	}
}

func TestResolveImageCommandEmptyWithInit(t *testing.T) {
	rootfs := t.TempDir()
	got, err := resolveImageCommand(rootfs, nil, true)
	if err != nil || got != nil {
		t.Fatalf("empty under the init: %q, %v; want no command and no error", got, err)
	}
	got, err = resolveImageCommand(rootfs, []string{"/app/run.sh"}, true)
	if err != nil || !slices.Equal(got, []string{rootfs + "/app/run.sh"}) {
		t.Fatalf("a command under the init: %q, %v", got, err)
	}
}

func TestSandboxArgvInitWrap(t *testing.T) {
	old := sandboxExecPath
	sandboxExecPath = filepath.Join(t.TempDir(), "fake-sandbox-exec")
	t.Cleanup(func() { sandboxExecPath = old })
	const hull = "/opt/hull/bin/hull"
	head := []string{sandboxExecPath, "-f", "/i/profile.sb", "/bin/sh", "-c", sandboxScript, "hull-process", "/i/home"}

	cases := []struct {
		name   string
		holdFD int
		cmd    []string
		want   []string
	}{
		{"command", -1, []string{"/r/bin/app", "--flag"}, []string{hull, "__init", "--", "/r/bin/app", "--flag"}},
		{"no command", -1, nil, []string{hull, "__init"}},
		{"gateway", proxyHoldFD, []string{"app"}, []string{hull, "__init", "--hold-fd", "4", "--stop-sandbox", "--", "app"}},
		{"gateway with no command", proxyHoldFD, nil, []string{hull, "__init", "--hold-fd", "4", "--stop-sandbox"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := sandboxArgv("/i/profile.sb", "/i/home", initCommand(hull, tc.holdFD, tc.cmd))
			if want := slices.Concat(head, tc.want); err != nil || !slices.Equal(got, want) {
				t.Fatalf("argv %q, %v\nwant %q", got, err, want)
			}
		})
	}
	// Without the init the command is argv as it was.
	if got := initCommand("", proxyHoldFD, []string{"/r/bin/app"}); !slices.Equal(got, []string{"/r/bin/app"}) {
		t.Errorf("initCommand with no init = %q", got)
	}
}

func TestResolveImageCwd(t *testing.T) {
	rootfs := t.TempDir()
	if err := os.MkdirAll(filepath.Join(rootfs, "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rootfs, "file"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	vols := []string{"/Users/me/proj", "/Users/me/data:ro"}
	for _, tc := range []struct{ workdir, want string }{
		{"", "/h"},
		{"/app", rootfs + "/app"},
		{"/app/", rootfs + "/app"},
		{"/Users/me/proj", "/Users/me/proj"},
		{"/Users/me/data", "/Users/me/data"},
		{"/missing", "/h"},
		{"/file", "/h"},
		{"app", "/h"},
	} {
		if got := resolveImageCwd(rootfs, tc.workdir, "/h", vols); got != tc.want {
			t.Errorf("resolveImageCwd(%q) = %q, want %q", tc.workdir, got, tc.want)
		}
	}
}

func TestRealPathUnder(t *testing.T) {
	dir := t.TempDir()
	got, err := realPathUnder(dir)
	if err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("realPathUnder(%s) = %s, want %s", dir, got, want)
	}
	// t.TempDir is under /var/folders, which is /private/var/folders.
	if strings.HasPrefix(dir, "/var/") && !strings.HasPrefix(got, "/private/var/") {
		t.Fatalf("realPathUnder(%s) = %s, want the /private/var form", dir, got)
	}
	if _, err := realPathUnder(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("a missing path resolved")
	}
}
