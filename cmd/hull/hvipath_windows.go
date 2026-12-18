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
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// hviEnv names the hvi binary to run, ahead of the places hull looks.
const hviEnv = "HULL_HVI"

// hviPath finds hvi.exe: HULL_HVI when set, which must exist and be named
// hvi.exe, then hvi.exe
// beside hull.exe, then PATH. The result is absolute, since it is recorded
// as the first word of the instance's command line and compared with the
// image path of the process later.
func hviPath() (string, error) {
	if p := os.Getenv(hviEnv); p != "" {
		abs, err := filepath.Abs(p)
		if err != nil {
			return "", fmt.Errorf("%s=%s: %w", hviEnv, p, err)
		}
		info, err := os.Stat(abs)
		if err != nil {
			return "", fmt.Errorf("%s=%s: %w", hviEnv, p, err)
		}
		if info.IsDir() {
			return "", fmt.Errorf("%s=%s is a directory, not hvi.exe", hviEnv, p)
		}
		// hull recognises its VMM by the image name, so a copy under
		// another name would run but could not be stopped or removed.
		if !strings.EqualFold(filepath.Base(abs), vmmImageName) {
			return "", fmt.Errorf("%s=%s: the file must be named %s", hviEnv, p, vmmImageName)
		}
		return abs, nil
	}
	if self, err := os.Executable(); err == nil {
		beside := filepath.Join(filepath.Dir(self), "hvi.exe")
		if info, err := os.Stat(beside); err == nil && !info.IsDir() {
			return beside, nil
		}
	}
	if p, err := exec.LookPath("hvi.exe"); err == nil {
		return filepath.Abs(p)
	}
	return "", fmt.Errorf("hvi.exe not found: set %s, or put hvi.exe beside hull.exe or on PATH", hviEnv)
}
