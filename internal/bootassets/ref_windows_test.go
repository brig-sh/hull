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

package bootassets

import (
	"path/filepath"
	"runtime"
	"testing"
)

// There is no windows bundle. The guest is Linux, so a Windows host takes
// the linux bundle of its architecture, and the amd64 kernel is a bzImage.
func TestRefNamesTheLinuxBundleOnWindows(t *testing.T) {
	t.Setenv("HULL_BOOT_ASSETS_REF", "")
	want := DefaultRepo + ":" + BundleVersion + "-linux-" + runtime.GOARCH
	if got := Ref(); got != want {
		t.Fatalf("Ref() = %q, want %q", got, want)
	}
}

func TestDirFallsBackToLocalAppData(t *testing.T) {
	local := t.TempDir()
	t.Setenv("LOCALAPPDATA", local)
	t.Setenv("HULL_BOOT_ASSETS", "")
	t.Setenv("BRIG_BOOT_ASSETS", "")
	got, err := Dir("")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(local, "hull", "assets"); got != want {
		t.Fatalf("Dir = %q, want %q", got, want)
	}
	t.Setenv("LOCALAPPDATA", "relative")
	if got, err := Dir(""); err == nil {
		t.Fatalf("Dir with a relative %%LOCALAPPDATA%% = %q, want an error", got)
	}
}

func TestDirUnderTheStoreOnWindows(t *testing.T) {
	t.Setenv("HULL_BOOT_ASSETS", "")
	t.Setenv("BRIG_BOOT_ASSETS", "")
	store := filepath.Join(t.TempDir(), "store")
	got, err := Dir(store)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(store, "assets"); got != want {
		t.Fatalf("Dir = %q, want %q", got, want)
	}
}
