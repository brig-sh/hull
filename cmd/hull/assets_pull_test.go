// Copyright (c) 2026, NOFire AI
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/brig-sh/hull/internal/bootassets"
)

// seedRecordedAssets puts a kernel and an initrd into dir with a provenance
// record naming ref, as a fetch of ref leaves them.
func seedRecordedAssets(t *testing.T, dir, ref string) {
	t.Helper()
	files := ""
	for i, name := range []string{bootassets.KernelName(), bootassets.InitrdName} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("not a kernel"), 0o644); err != nil {
			t.Fatal(err)
		}
		if i > 0 {
			files += ","
		}
		files += `"` + name + `":{"sha256":"0","size":12}`
	}
	record := `{"ref":"` + ref + `","digest":"sha256:0","files":{` + files + `}}`
	if err := os.WriteFile(filepath.Join(dir, "provenance.json"), []byte(record), 0o644); err != nil {
		t.Fatal(err)
	}
}

// pullAssets runs `hull assets pull` with args and returns what it printed and
// its error.
func pullAssets(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	app := newApp()
	app.Writer = &out
	err := app.Run(context.Background(), append([]string{"hull", "assets", "pull"}, args...))
	return out.String(), err
}

// A cache fetched from another reference is another hull's bundle. A pull
// fetches the one asked for instead of calling it present, or a host made
// ready for an offline run finds out at the run. The reference here is one
// hull refuses before any network, so the attempt shows as that refusal.
func TestAssetsPullFetchesOverAnotherReference(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HULL_BOOT_ASSETS", dir)
	seedRecordedAssets(t, dir, bootassets.DefaultRepo+":0.2.0-old")

	want := "example.invalid/boot-assets:1"
	out, err := pullAssets(t, want)
	if strings.Contains(out, "already present") {
		t.Fatalf("pull called a cache from another reference present:\n%s", out)
	}
	if !strings.Contains(out, "are "+bootassets.DefaultRepo+":0.2.0-old, not "+want+"; fetching it") {
		t.Errorf("pull did not say it fetches over the old reference:\n%s", out)
	}
	if err == nil || !strings.Contains(err.Error(), "example.invalid") {
		t.Errorf("pull of %s: err = %v, want the fetch's refusal", want, err)
	}
}

// The same reference, or files with no record, stay as they are and need no
// registry.
func TestAssetsPullKeepsTheSameReference(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HULL_BOOT_ASSETS", dir)
	ref := bootassets.DefaultRepo + ":0.2.1-test"
	seedRecordedAssets(t, dir, ref)

	out, err := pullAssets(t, ref)
	if err != nil {
		t.Fatalf("pull of the cached reference: %v", err)
	}
	if !strings.Contains(out, "already present") {
		t.Errorf("pull of the cached reference printed %q, want already present", out)
	}

	if err := os.Remove(filepath.Join(dir, "provenance.json")); err != nil {
		t.Fatal(err)
	}
	out, err = pullAssets(t, "example.invalid/boot-assets:1")
	if err != nil || !strings.Contains(out, "already present") {
		t.Errorf("pull over files with no record: %q, %v; want already present", out, err)
	}
}
