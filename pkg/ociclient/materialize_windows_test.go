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

package ociclient

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/brig-sh/hull/pkg/store"
)

// A pull on Windows fails with the reason before it fetches anything: the
// reference names a registry that does not resolve, so reaching the network
// would fail differently. It leaves nothing in the store.
func TestWindowsPullNamesTheRootfsBuilder(t *testing.T) {
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_, err = New(s).PullPlatform(t.Context(), "registry.invalid/x:1", DefaultPlatform)
	const want = "building the image root filesystem is not ported to Windows yet"
	if err == nil || err.Error() != want {
		t.Fatalf("PullPlatform error = %v, want %q", err, want)
	}
	if entries, err := os.ReadDir(filepath.Join(s.RootDir(), "images")); err != nil || len(entries) != 0 {
		t.Fatalf("the failed pull left something in images/: %v, %v", entries, err)
	}
	if err := New(s).GenerateBundle(t.TempDir(), "sha256:00", nil); err == nil || err.Error() != want {
		t.Fatalf("GenerateBundle error = %v, want %q", err, want)
	}
}

func TestWindowsDefaultPlatformIsTheHostArch(t *testing.T) {
	if want := "linux/" + runtime.GOARCH; DefaultPlatform != want {
		t.Fatalf("DefaultPlatform = %q, want %q", DefaultPlatform, want)
	}
}
