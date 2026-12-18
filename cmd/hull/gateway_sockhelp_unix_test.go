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

//go:build darwin || linux

package main

import (
	"os"
	"testing"
)

// shortSocketDir returns a directory whose paths fit in sun_path.
//
// Deliberately not t.TempDir(): TMPDIR on darwin is already 49 bytes before
// the test name and the /001 element, and claimUnixSocket calls
// checkUnixSocketPath first, so an over-long path would fail on length
// before the dial policy is ever reached and every assertion below would
// pass for the wrong reason. oneshot_prewarm_test.go:73 does the same thing
// for the same reason.
func shortSocketDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "hull-gw-")
	if err != nil {
		t.Fatalf("temp dir: %v", err)
	}
	t.Cleanup(func() {
		// Restore search permission first: a case that denies it would
		// otherwise leave a directory the cleanup cannot walk.
		_ = os.Chmod(dir, 0o700)
		_ = os.RemoveAll(dir)
	})
	return dir
}

// testTmpBase is where tests make the short directories their socket paths
// need, and testAbsDir an absolute directory for paths that are never
// created.
const (
	testTmpBase = "/tmp"
	testAbsDir  = "/tmp/"
)
