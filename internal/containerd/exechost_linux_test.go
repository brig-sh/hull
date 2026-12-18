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

//go:build linux

package containerd

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeTool writes an executable script with body at path.
func writeTool(t *testing.T, path, body string) {
	t.Helper()
	err := os.WriteFile(path, []byte(body), 0o755)
	if err != nil {
		t.Fatal(err)
	}
}

// fileDigest returns the digest of the file at path, "sha256:<hex>".
func fileDigest(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func TestHostBinaryDigest(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "tool")
	writeTool(t, bin, "#!/bin/sh\necho tool\n")
	link := filepath.Join(dir, "link")
	err := os.Symlink(bin, link)
	if err != nil {
		t.Fatal(err)
	}
	resolved, digest, err := HostBinaryDigest(link)
	if err != nil {
		t.Fatal(err)
	}
	wantReal, err := filepath.EvalSymlinks(bin)
	if err != nil {
		t.Fatal(err)
	}
	if resolved != wantReal || digest != fileDigest(t, bin) {
		t.Errorf("HostBinaryDigest(%s) = %s, %s; want %s, %s", link, resolved, digest, wantReal, fileDigest(t, bin))
	}

	plain := filepath.Join(dir, "plain")
	err = os.WriteFile(plain, []byte("#!/bin/sh\n"), 0o644)
	if err != nil {
		t.Fatal(err)
	}
	for path, msg := range map[string]string{
		dir:                           "not an executable regular file",
		plain:                         "not an executable regular file",
		"usr/bin/true":                "absolute path",
		filepath.Join(dir, "missing"): "no such file",
	} {
		_, _, err := HostBinaryDigest(path)
		if err == nil || !strings.Contains(err.Error(), msg) {
			t.Errorf("HostBinaryDigest(%s): %v, want %q", path, err, msg)
		}
	}
}

func TestVerifyExecHost(t *testing.T) {
	err := VerifyExecHost("img", map[string]string{LabelName: "img"})
	if err != nil {
		t.Fatalf("an instance without --exec-host: %v", err)
	}
	bin := filepath.Join(t.TempDir(), "tool")
	writeTool(t, bin, "#!/bin/sh\necho original\n")
	resolved, digest, err := HostBinaryDigest(bin)
	if err != nil {
		t.Fatal(err)
	}
	labels := map[string]string{LabelExecHost: resolved, LabelExecHostDigest: digest}
	err = VerifyExecHost("bin", labels)
	if err != nil {
		t.Fatalf("a matching binary: %v", err)
	}

	writeTool(t, bin, "#!/bin/sh\necho swapped\n")
	err = VerifyExecHost("bin", labels)
	want := "instance bin: --exec-host " + resolved + " changed since the run recorded it (sha256 " +
		fileDigest(t, bin) + ", recorded " + digest + ")"
	if !errors.Is(err, ErrExecHostChanged) || err.Error() != want {
		t.Errorf("a changed binary: %v, want %s", err, want)
	}

	err = os.Remove(bin)
	if err != nil {
		t.Fatal(err)
	}
	err = VerifyExecHost("bin", labels)
	if err == nil || !strings.Contains(err.Error(), "no such file") {
		t.Errorf("a removed binary: %v, want it refused", err)
	}
}
