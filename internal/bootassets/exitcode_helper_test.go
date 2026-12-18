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

package bootassets

import (
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"testing"
)

// exitCommand is a command that exits with code, through the platform's shell.
func exitCommand(code int) *exec.Cmd {
	if runtime.GOOS == "windows" {
		return exec.Command("cmd", "/c", fmt.Sprintf("exit %d", code))
	}
	return exec.Command("sh", "-c", fmt.Sprintf("exit %d", code))
}

// exitErr is a real *exec.ExitError carrying the given code.
//
// It runs a process to get one, because that is what the classifier reads and
// a hand-rolled errors.New("exit status 12") is precisely the fiction that let
// the old string-matching taxonomy look correct in tests while being wrong
// against the real binary.
func exitErr(t *testing.T, code int) error {
	t.Helper()
	err := exitCommand(code).Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("wanted an ExitError for code %d, got %v", code, err)
	}
	if ee.ExitCode() != code {
		t.Fatalf("exit code = %d, want %d", ee.ExitCode(), code)
	}
	return err
}
