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

//go:build !windows

package bootassets

import (
	"runtime"
	"testing"
)

// The platform lives in the tag, not in an index, so the default reference has
// to name this host exactly, and the release this hull boots: the immutable
// version tag, never the moving one.
func TestRefNamesTheHostPlatform(t *testing.T) {
	t.Setenv("HULL_BOOT_ASSETS_REF", "")
	got := Ref()
	want := DefaultRepo + ":" + BundleVersion + "-" + runtime.GOOS + "-" + runtime.GOARCH
	if got != want {
		t.Fatalf("Ref() = %q, want %q", got, want)
	}
}
