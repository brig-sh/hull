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

//go:build darwin || linux || windows

package main

import (
	"net"
	"os"
	"path/filepath"
	"testing"
)

// socketPath joins name onto dir and asserts up front that the result is a
// path claimUnixSocket will actually try to dial, so a future TMPDIR change
// fails loudly here instead of quietly turning these into length tests.
func socketPath(t *testing.T, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if len(p) > unixSocketPathMax {
		t.Fatalf("test socket path is %d bytes, over the %d-byte sun_path budget: %s", len(p), unixSocketPathMax, p)
	}
	return p
}

// staleSocketFile leaves a socket file at path with no listener behind it:
// what a crashed gateway leaves on disk. Dialling it is refused.
func staleSocketFile(t *testing.T, path string) {
	t.Helper()
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen %s: %v", path, err)
	}
	ul, ok := l.(*net.UnixListener)
	if !ok {
		t.Fatalf("listener at %s is %T, want *net.UnixListener", path, l)
	}
	ul.SetUnlinkOnClose(false)
	if err := ul.Close(); err != nil {
		t.Fatalf("close %s: %v", path, err)
	}
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("socket file must survive its listener for this case: %v", err)
	}
}
