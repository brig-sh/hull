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

//go:build linux || darwin

package procinit

import (
	"errors"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"testing"
)

// asInitEnv makes this test binary run as the init, with its arguments, in
// place of the tests.
const asInitEnv = "PROCINIT_TEST_AS_INIT"

func TestMain(m *testing.M) {
	if os.Getenv(asInitEnv) == "1" {
		os.Exit(Main(os.Args[1:]))
	}
	os.Exit(m.Run())
}

// initCommand returns a command that runs this test binary as the init with
// args.
func initCommand(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, args...)
	// A -race binary sleeps 1 s at exit by default, which the timing
	// tests would count against the init.
	cmd.Env = append(os.Environ(), asInitEnv+"=1", "GORACE=atexit_sleep_ms=0")
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	return cmd
}

// exitCode returns the status of a command that has finished. It fails the
// test when the command did not run.
func exitCode(t *testing.T, err error) int {
	t.Helper()
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("init did not run: %v", err)
	}
	return ee.ExitCode()
}

func TestParseArgs(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want Config
		bad  bool
	}{
		{name: "idle", args: nil, want: Config{HoldFD: -1}},
		{name: "separator alone", args: []string{"--"}, want: Config{HoldFD: -1}},
		{name: "command", args: []string{"--", "cmd", "a", "b"},
			want: Config{Command: []string{"cmd", "a", "b"}, HoldFD: -1}},
		{name: "command takes flags", args: []string{"--", "ls", "--hold-fd", "3"},
			want: Config{Command: []string{"ls", "--hold-fd", "3"}, HoldFD: -1}},
		{name: "hold fd", args: []string{"--hold-fd", "3", "--", "x"},
			want: Config{Command: []string{"x"}, HoldFD: 3}},
		{name: "hold fd, idle", args: []string{"--hold-fd", "4"}, want: Config{HoldFD: 4}},
		{name: "bad flag", args: []string{"--nope", "--", "x"}, bad: true},
		{name: "command without separator", args: []string{"x"}, bad: true},
		{name: "missing fd value", args: []string{"--hold-fd"}, bad: true},
		{name: "fd not a number", args: []string{"--hold-fd", "x", "--", "y"}, bad: true},
		{name: "negative fd", args: []string{"--hold-fd", "-1"}, bad: true},
		{name: "status", args: []string{"--status", "/dev/s", "--", "x"},
			want: Config{Command: []string{"x"}, HoldFD: -1, Status: "/dev/s"}},
		{name: "status and hold fd", args: []string{"--hold-fd", "4", "--status", "/dev/s"},
			want: Config{HoldFD: 4, Status: "/dev/s"}},
		{name: "stop sandbox", args: []string{"--hold-fd", "4", "--stop-sandbox", "--", "x"},
			want: Config{Command: []string{"x"}, HoldFD: 4, StopSandbox: true}},
		{name: "stop sandbox without hold fd", args: []string{"--stop-sandbox"}, bad: true},
		{name: "stop sandbox without hold fd, command", args: []string{"--stop-sandbox", "--", "x"}, bad: true},
		{name: "missing status path", args: []string{"--status"}, bad: true},
		{name: "empty status path", args: []string{"--status", "", "--", "x"}, bad: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseArgs(tc.args)
			if tc.bad {
				if err == nil {
					t.Fatalf("ParseArgs(%q) = %+v, want an error", tc.args, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseArgs(%q): %v", tc.args, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("ParseArgs(%q) = %+v, want %+v", tc.args, got, tc.want)
			}
		})
	}
}

func TestParseStatus(t *testing.T) {
	for _, err := range []error{nil, errors.New("x: command not found"), errors.New("two\nlines")} {
		line := statusLine(err)
		if !strings.HasSuffix(line, "\n") || strings.Count(line, "\n") != 1 {
			t.Fatalf("statusLine(%v) = %q, want one line", err, line)
		}
		got := ParseStatus(strings.TrimSuffix(line, "\n"))
		switch {
		case err == nil && got != nil:
			t.Errorf("ParseStatus(%q) = %v, want nil", line, got)
		case err != nil && (got == nil || got.Error() != strings.ReplaceAll(err.Error(), "\n", " ")):
			t.Errorf("ParseStatus(%q) = %v, want %q", line, got, err)
		}
	}
	if err := ParseStatus("what"); err == nil || !strings.Contains(err.Error(), "unknown status") {
		t.Errorf("ParseStatus(what) = %v, want an unknown status", err)
	}
}

func TestMainRefusesBadArgs(t *testing.T) {
	if got := Main([]string{"--nope"}); got != exitInitFailed {
		t.Fatalf("Main(--nope) = %d, want %d", got, exitInitFailed)
	}
}
