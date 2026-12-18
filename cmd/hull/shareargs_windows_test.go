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
	"path/filepath"
	"strings"
	"testing"
)

func TestWindowsSharesResolveToAbsoluteDirectories(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	shares, err := windowsShares([]string{a + ":/work", filepath.ToSlash(b) + ":/data:ro"})
	if err != nil {
		t.Fatal(err)
	}
	if len(shares) != 2 {
		t.Fatalf("shares = %+v", shares)
	}
	if shares[0].host != a || shares[0].guest != "/work" || shares[0].tag != "share0" || shares[0].readOnly {
		t.Errorf("first share = %+v", shares[0])
	}
	// filepath.Abs cleans a forward-slash path into its backslash form.
	if shares[1].host != filepath.Clean(b) || shares[1].guest != "/data" || shares[1].tag != "share1" || !shares[1].readOnly {
		t.Errorf("second share = %+v", shares[1])
	}
}

func TestWindowsSharesTakeARelativeHostAgainstTheWorkingDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	shares, err := windowsShares([]string{`.\sub:/w`})
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, "sub"); shares[0].host != want {
		t.Errorf("host = %q, want %q", shares[0].host, want)
	}
}

func TestWindowsSharesExpandTheUserProfile(t *testing.T) {
	home := t.TempDir()
	if err := os.Mkdir(filepath.Join(home, "proj"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("USERPROFILE", home)
	shares, err := windowsShares([]string{`~\proj:/src`})
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(home, "proj"); shares[0].host != want {
		t.Errorf("host = %q, want %q", shares[0].host, want)
	}
}

// Every refusal is before a VM exists, and says which path or character.
func TestWindowsSharesRefuseWhatCannotBeShared(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "f.txt")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	comma := filepath.Join(dir, "a,b")
	if err := os.Mkdir(comma, 0o700); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "missing")
	cases := []struct {
		name  string
		specs []string
		want  []string
	}{
		{"same guest path twice", []string{dir + ":/w", dir + ":/w/"}, []string{"/w", "shared twice"}},
		{"a file", []string{file + ":/w"}, []string{file, "is a file"}},
		{"missing", []string{missing + ":/w"}, []string{missing, "not found"}},
		{"comma", []string{comma + ":/w"}, []string{"','", "a,b"}},
		{"no guest path, slashes", []string{filepath.ToSlash(dir)}, []string{"no guest path", windowsShareForm}},
		{"no guest path, backslashes", []string{dir}, []string{"no guest path"}},
		{"guest root", []string{dir + ":/"}, []string{"root"}},
		{"colon in the host path", []string{dir + `:/a:/b`}, []string{"':'"}},
		{"named volume", []string{`vol:/w`}, []string{"named volumes", `"vol"`}},
		{"named volume with a guest path", []string{`.\vol:/w`}, []string{"not found"}},
		{"space in the guest path", []string{dir + ":/a b"}, []string{"spaces"}},
		{"unknown mode", []string{dir + ":/w:rx"}, []string{`mode "rx"`}},
	}
	for _, tc := range cases {
		_, err := windowsShares(tc.specs)
		if err == nil {
			t.Errorf("%s: no error", tc.name)
			continue
		}
		for _, want := range tc.want {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: error %q does not contain %q", tc.name, err, want)
			}
		}
	}
}

// A run with a bad share fails before the store is touched.
func TestRunWithABadShareCreatesNothing(t *testing.T) {
	store := t.TempDir()
	err := newApp().Run(t.Context(), []string{"hull", "--store-dir", store,
		"run", "--name", "hullwin-share", "--shared-dir", `C:/work`, "alpine"})
	if err == nil || !strings.Contains(err.Error(), "no guest path") {
		t.Fatalf("error %v, want one saying there is no guest path", err)
	}
	if _, serr := os.Stat(filepath.Join(store, "instances", "hullwin-share")); !os.IsNotExist(serr) {
		t.Errorf("the instance directory exists after the refusal: %v", serr)
	}
}
