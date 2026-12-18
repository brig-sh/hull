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

package main

import (
	"context"
	"encoding/hex"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/urfave/cli/v3"
)

// The argument checks run, exec and the boot assets share between the
// builds, run on every OS the files are built for.

func TestValidPullPolicyTakesDockersThree(t *testing.T) {
	for _, p := range []string{pullMissing, pullAlways, pullNever} {
		if !validPullPolicy(p) {
			t.Errorf("validPullPolicy(%q) = false", p)
		}
	}
	for _, p := range []string{"", "Always", "if-not-present"} {
		if validPullPolicy(p) {
			t.Errorf("validPullPolicy(%q) = true", p)
		}
	}
}

func TestGenerateIDIsHexOfTheLength(t *testing.T) {
	a, b := generateID(8), generateID(8)
	if len(a) != 8 {
		t.Fatalf("generateID(8) = %q", a)
	}
	if _, err := hex.DecodeString(a); err != nil {
		t.Fatalf("generateID(8) = %q, not hex: %v", a, err)
	}
	if a == b {
		t.Fatalf("two IDs are both %q", a)
	}
}

func TestParseAnnotationEntriesKeepsTheValueWhole(t *testing.T) {
	got, err := parseAnnotationEntries([]string{"k=v1,v2", "e=", "x=a=b"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"k": "v1,v2", "e": "", "x": "a=b"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parseAnnotationEntries = %v, want %v", got, want)
	}
	for _, bad := range []string{"novalue", "=v"} {
		if _, err := parseAnnotationEntries([]string{bad}); err == nil {
			t.Errorf("parseAnnotationEntries(%q) = nil error", bad)
		}
	}
}

func TestSplitShareSpecTakesTheModeOff(t *testing.T) {
	for _, tc := range []struct {
		spec     string
		parts    []string
		readOnly bool
	}{
		{"./h:/g", []string{"./h", "/g"}, false},
		{"./h:/g:ro", []string{"./h", "/g"}, true},
		{"./h:/g:rw", []string{"./h", "/g"}, false},
	} {
		parts, ro, err := splitShareSpec("shared-dir", tc.spec)
		if err != nil || !reflect.DeepEqual(parts, tc.parts) || ro != tc.readOnly {
			t.Errorf("splitShareSpec(%q) = %q, %v, %v; want %q, %v", tc.spec, parts, ro, err, tc.parts, tc.readOnly)
		}
	}
	_, _, err := splitShareSpec("shared-dir", "./h:/g:rx")
	if err == nil || !strings.Contains(err.Error(), "invalid shared-dir mode") {
		t.Fatalf("a bad mode gave %v", err)
	}
}

func TestResolveShareHostWantsADirectory(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.Mkdir("dir", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("file", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := resolveShareHost("./dir"); err != nil || got != "./dir" {
		t.Errorf("resolveShareHost(./dir) = %q, %v", got, err)
	}
	for in, want := range map[string]string{
		"vol":       "named volumes are not supported",
		"./missing": "shared directory not found",
		"./file":    "is a file",
	} {
		if _, err := resolveShareHost(in); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("resolveShareHost(%q) = %v, want %q", in, err, want)
		}
	}
}

// execArgs and newExecOptions see the command line the exec command
// parsed, so the test parses one through it.
func parseExec(t *testing.T, argv ...string) *cli.Command {
	t.Helper()
	var got *cli.Command
	cmd := execCommand()
	cmd.Action = func(_ context.Context, c *cli.Command) error {
		got = c
		return nil
	}
	if err := cmd.Run(context.Background(), append([]string{"exec"}, argv...)); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestExecArgsWantsAnInstanceAndACommand(t *testing.T) {
	id, argv, err := execArgs(parseExec(t, "vm", "ls", "/"))
	if err != nil || id != "vm" || !reflect.DeepEqual(argv, []string{"ls", "/"}) {
		t.Fatalf("execArgs = %q, %q, %v", id, argv, err)
	}
	if _, _, err := execArgs(parseExec(t, "vm")); err == nil {
		t.Fatal("execArgs with no command = nil error")
	}
}

// With no terminal among the descriptors the session gets the fixed size
// and nothing to follow, and TERM is passed as a default.
func TestNewExecOptionsWithoutATerminal(t *testing.T) {
	t.Setenv("TERM", "xterm-test")
	t.Setenv("HULL_TEST_INHERITED", "from-host")
	pipe := int(newPipe(t).Fd())
	o, err := newExecOptions(parseExec(t, "-t", "-e", "A=1", "-e", "HULL_TEST_INHERITED", "vm", "sh"), pipe, pipe, pipe)
	if err != nil {
		t.Fatal(err)
	}
	if !o.tty || o.rows != fallbackRows || o.cols != fallbackCols || o.sizeFd != -1 || o.sizeFdIsTerminal {
		t.Errorf("options = %+v, want a tty of the fallback size with nothing to follow", o)
	}
	want := []string{"A=1", "HULL_TEST_INHERITED=from-host", "TERM=xterm-test"}
	if !reflect.DeepEqual(o.env, want) {
		t.Errorf("env = %q, want %q", o.env, want)
	}
	o, err = newExecOptions(parseExec(t, "vm", "sh"), pipe, pipe, pipe)
	if err != nil || o.tty || len(o.env) != 0 {
		t.Errorf("without -t: %+v, %v", o, err)
	}
}

func TestCheckBootPairWantsBothOrNeither(t *testing.T) {
	if err := checkBootPair("", ""); err != nil {
		t.Errorf("neither: %v", err)
	}
	if err := checkBootPair("k", "i"); err != nil {
		t.Errorf("both: %v", err)
	}
	if err := checkBootPair("k", ""); err == nil {
		t.Error("a kernel alone was accepted")
	}
}

// A kernel and initrd with no provenance record beside them are booted as
// given, and a run with neither checks nothing.
func TestVerifyContainerBootAssetsReadsTheRecord(t *testing.T) {
	dir := t.TempDir()
	kernel, initrd := filepath.Join(dir, "kernel"), filepath.Join(dir, "initrd")
	for _, p := range []string{kernel, initrd} {
		if err := os.WriteFile(p, []byte(p), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := verifyContainerBootAssets("", ""); err != nil {
		t.Errorf("no assets: %v", err)
	}
	if err := verifyContainerBootAssets(kernel, initrd); err != nil {
		t.Errorf("no record: %v", err)
	}
}
