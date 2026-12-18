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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urfave/cli/v3"
)

func TestParseVolumeSpecOnWindows(t *testing.T) {
	for _, tc := range []struct {
		spec string
		host string
		ro   bool
	}{
		{`C:\work`, `C:\work`, false},
		{`C:\work:ro`, `C:\work`, true},
		{`c:/work/:RW`, `c:\work`, false},
		{`C:\work:C:\work`, `C:\work`, false},
		{`C:\work:c:\WORK:ro`, `C:\work`, true},
	} {
		host, ro, err := parseVolumeSpec(tc.spec)
		if err != nil || host != tc.host || ro != tc.ro {
			t.Errorf("parseVolumeSpec(%q) = %q, %v, %v; want %q, %v", tc.spec, host, ro, err, tc.host, tc.ro)
		}
	}
	for _, spec := range []string{`work`, `\work`, `C:\work:D:\other`, `C:\work:rx`, `C:\a:b`} {
		if host, _, err := parseVolumeSpec(spec); err == nil {
			t.Errorf("parseVolumeSpec(%q) = %q, want an error", spec, host)
		}
	}
}

func TestMapImagePathKeepsPathsUnderTheRoot(t *testing.T) {
	root := `D:\store\images\sha256-ab\rootfs`
	for in, want := range map[string]string{
		`C:\app\run.exe`: root + `\app\run.exe`,
		`/app/run.exe`:   root + `\app\run.exe`,
		`\app`:           root + `\app`,
		`C:\..\..\x`:     root + `\x`,
	} {
		if got := mapImagePath(root, in); !strings.EqualFold(got, want) && filepath.Clean(got) != want {
			t.Errorf("mapImagePath(%q) = %q, want %q", in, got, want)
		}
	}
	if got := mapImagePathList(root, `C:\a;;C:\b`); got != root+`\a;;`+root+`\b` {
		t.Errorf("mapImagePathList = %q", got)
	}
}

func TestResolveImageCommandOnWindows(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "app"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "app", "tool.exe"), []byte("MZ"), 0o700); err != nil {
		t.Fatal(err)
	}
	got, err := resolveImageCommand(root, nil, []string{`C:\app\tool.exe`, "-x"})
	if err != nil || got[0] != filepath.Join(root, "app", "tool.exe") || got[1] != "-x" {
		t.Errorf("absolute: %v, %v", got, err)
	}
	got, err = resolveImageCommand(root, []string{`PATH=C:\app`}, []string{"tool"})
	if err != nil || got[0] != filepath.Join(root, "app", "tool.exe") {
		t.Errorf("on the image PATH: %v, %v", got, err)
	}
	if _, err := resolveImageCommand(root, nil, []string{`C:\app\missing.exe`}); err == nil {
		t.Error("a command that is not in the image resolved")
	}
	if _, err := resolveImageCommand(root, nil, nil); err == nil {
		t.Error("an empty command resolved")
	}
}

// The command's environment keeps only the host variables a program needs,
// points the profile and temporary variables into the instance, puts the
// image's PATH, mapped, before the host's, and lets --env win, by name
// without regard to case.
func TestProcessEnv(t *testing.T) {
	host := []string{`Path=C:\Windows`, `SystemRoot=C:\Windows`, `AWS_SECRET_ACCESS_KEY=x`, `TEMP=C:\Users\me\Temp`}
	env := processEnv(host, `D:\i\home`, `D:\i\tmp`, `D:\img`, []string{`PATH=C:\app`, `FOO=image`},
		[]string{`foo=cli`}, "127.1.2.3", "")
	get := func(k string) (string, int) {
		n, v := 0, ""
		for _, kv := range env {
			if name, val, _ := strings.Cut(kv, "="); strings.EqualFold(name, k) {
				n++
				v = val
			}
		}
		return v, n
	}
	for k, want := range map[string]string{
		"SystemRoot": `C:\Windows`, "USERPROFILE": `D:\i\home`, "TEMP": `D:\i\tmp`, "TMP": `D:\i\tmp`,
		"PATH": `D:\img\app;C:\Windows`, "FOO": "cli", "HULL_LOOPBACK_ADDR": "127.1.2.3",
	} {
		if got, n := get(k); got != want || n != 1 {
			t.Errorf("%s = %q (%d entries), want %q once", k, got, n, want)
		}
	}
	if slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, "AWS_") }) {
		t.Errorf("a host secret reached the command: %v", env)
	}
}

// The proxy variables come after --env, so a user's HTTP_PROXY cannot point
// the instance around its gateway, and NO_PROXY keeps the relay address off
// the proxy.
func TestProcessEnvProxyWindows(t *testing.T) {
	env := processEnv(nil, `D:\i\home`, `D:\i\tmp`, "", nil,
		[]string{`HTTP_PROXY=http://elsewhere:1`, `no_proxy=*`}, "127.1.2.3", "127.1.2.3:4567")
	got := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		k = strings.ToUpper(k)
		if _, dup := got[k]; dup {
			t.Errorf("%s is set twice: %v", k, env)
		}
		got[k] = v
	}
	for k, want := range map[string]string{
		"HTTP_PROXY":  "http://127.1.2.3:4567",
		"HTTPS_PROXY": "http://127.1.2.3:4567",
		"NO_PROXY":    "127.1.2.3,localhost",
	} {
		if got[k] != want {
			t.Errorf("%s = %q, want %q", k, got[k], want)
		}
	}

	env = processEnv(nil, `D:\i\home`, `D:\i\tmp`, "", nil, nil, "127.1.2.3", "")
	if slices.ContainsFunc(env, func(kv string) bool {
		return strings.Contains(strings.ToUpper(kv), "PROXY=")
	}) {
		t.Errorf("an instance with no gateway got proxy variables: %v", env)
	}
}

func TestProcessInitWrapWindows(t *testing.T) {
	exe := `D:\s\instances\a\bin\hull.exe`
	if got, want := initCommand(exe, []string{`C:\app\run.exe`, "-x", "--"}),
		[]string{exe, "__init", "--", `C:\app\run.exe`, "-x", "--"}; !slices.Equal(got, want) {
		t.Errorf("initCommand with a command = %q, want %q", got, want)
	}
	if got, want := initCommand(exe, nil), []string{exe, "__init"}; !slices.Equal(got, want) {
		t.Errorf("initCommand with no command = %q, want %q", got, want)
	}
}

// runFlagCheck parses args as hull run does and returns what
// checkProcessRunFlags and processInitMode make of them.
func runFlagCheck(t *testing.T, args ...string) (string, error) {
	t.Helper()
	run := runCommand()
	var mode string
	var checkErr error
	run.Action = func(_ context.Context, cmd *cli.Command) error {
		if checkErr = checkProcessRunFlags(cmd); checkErr == nil {
			mode, checkErr = processInitMode(cmd)
		}
		return nil
	}
	if err := run.Run(context.Background(), append([]string{"run"}, args...)); err != nil {
		t.Fatalf("parse %q: %v", args, err)
	}
	return mode, checkErr
}

func TestProcessRunGatewayCidrRefusedWindows(t *testing.T) {
	_, err := runFlagCheck(t, "--isolation", "process", "--gateway-sock", `C:\gw\gw.sock`,
		"--gateway-cidr", "10.87.0.10/24", "img")
	if err == nil || !strings.Contains(err.Error(), "--gateway-cidr") || !strings.Contains(err.Error(), "proxy member") {
		t.Errorf("--gateway-cidr on a process run: %v, want the proxy member refusal", err)
	}
	if _, err := runFlagCheck(t, "--isolation", "process", "--gateway-sock", `C:\gw\gw.sock`, "img"); err != nil {
		t.Errorf("--gateway-sock on a process run: %v", err)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--isolation", "process", "--init", "urunit", "img"}, "--init urunit"},
		{[]string{"--isolation", "process", "--init", "tini", "img"}, `invalid --init "tini"`},
		{[]string{"--init", "hull", "img"}, "--init needs --isolation process"},
		{[]string{"--isolation", "process", "--exec-host", `C:\tools\t.exe`, "--exec-host-dir", `C:\tools`, "img"},
			"--exec-host-dir is Linux only"},
	} {
		if _, err := runFlagCheck(t, tc.args...); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("run %q: %v, want an error with %q", tc.args, err, tc.want)
		}
	}
	for arg, want := range map[string]string{"": initHull, "auto": initHull, "hull": initHull, "none": initNone} {
		args := []string{"--isolation", "process", "img"}
		if arg != "" {
			args = append([]string{"--init", arg}, args...)
		}
		if mode, err := runFlagCheck(t, args...); err != nil || mode != want {
			t.Errorf("run %q: init %q, %v; want %q", args, mode, err, want)
		}
	}
}

func TestProcessHostReadyLine(t *testing.T) {
	for line, want := range map[string]int{
		"ready":             0,
		"ready proxy=8080":  8080,
		"ready proxy=65535": 65535,
	} {
		if port, ok := parseReadyLine(line); !ok || port != want {
			t.Errorf("parseReadyLine(%q) = %d, %v; want %d", line, port, ok, want)
		}
	}
	for _, line := range []string{"", "readyx", "ready proxy=", "ready proxy=0", "ready proxy=70000",
		"ready proxy=x", "gateway C:\\gw.sock: refused"} {
		if port, ok := parseReadyLine(line); ok {
			t.Errorf("parseReadyLine(%q) = %d, true; want a refusal", line, port)
		}
	}
	port, err := readReady(strings.NewReader("ready proxy=4567\n"), "host")
	if err != nil || port != 4567 {
		t.Errorf("readReady = %d, %v; want 4567", port, err)
	}
	if _, err := readReady(strings.NewReader("join refused\n"), "host"); err == nil ||
		!strings.Contains(err.Error(), "join refused") {
		t.Errorf("readReady of an error line = %v, want the line in the error", err)
	}
}
