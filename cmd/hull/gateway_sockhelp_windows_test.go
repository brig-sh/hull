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
	"os"
	"testing"

	"github.com/brig-sh/hull/pkg/store"
)

// shortSocketDir returns an owner-only directory whose paths fit in the 108
// bytes of a socket address, which is what the gateway demands of the
// directory of its API socket. It is not t.TempDir(), whose name carries
// the test's name and would make a path that fails on length before the
// behaviour under test is reached.
func shortSocketDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "hull-gw-")
	if err != nil {
		t.Fatalf("temp dir: %v", err)
	}
	// MkdirTemp made it with the inherited access list; replace it with one
	// made the way the gateway makes its own.
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := store.MkdirOwnerOnly(dir); err != nil {
		t.Fatalf("owner-only dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// testTmpBase is where tests make the directories their socket paths need:
// the default temporary directory. testAbsDir is an absolute directory for
// paths that are never created.
const (
	testTmpBase = ""
	testAbsDir  = `C:\tmp\`
)
