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

//go:build darwin

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/brig-sh/hull/pkg/store"
)

func fileDigest(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func TestHostBinaryDigest(t *testing.T) {
	resolved, digest, err := hostBinaryDigest("/usr/bin/true")
	if err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks("/usr/bin/true")
	if err != nil {
		t.Fatal(err)
	}
	if resolved != want || digest != fileDigest(t, want) {
		t.Fatalf("hostBinaryDigest = %s, %s; want %s, %s", resolved, digest, want, fileDigest(t, want))
	}

	// A symlink resolves to the file it names.
	dir := t.TempDir()
	link := filepath.Join(dir, "link")
	if err := os.Symlink("/usr/bin/true", link); err != nil {
		t.Fatal(err)
	}
	if resolved, _, err := hostBinaryDigest(link); err != nil || resolved != want {
		t.Fatalf("symlink: %s, %v", resolved, err)
	}

	plain := filepath.Join(dir, "plain")
	if err := os.WriteFile(plain, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for path, msg := range map[string]string{
		dir:                           "not an executable regular file",
		plain:                         "not an executable regular file",
		"usr/bin/true":                "absolute path",
		filepath.Join(dir, "missing"): "no such file",
	} {
		if _, _, err := hostBinaryDigest(path); err == nil || !strings.Contains(err.Error(), msg) {
			t.Errorf("hostBinaryDigest(%s): %v, want %q", path, err, msg)
		}
	}
}

// The digest of the binary at its own path is checked before a start and an
// exec: a binary changed after the run, by something outside the instance,
// is refused, naming both digests.
func TestVerifyHostBinary(t *testing.T) {
	if err := verifyHostBinary(&store.InstanceState{ID: "img"}); err != nil {
		t.Fatalf("an image instance: %v", err)
	}
	bin := filepath.Join(t.TempDir(), "tool")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho original\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	resolved, digest, err := hostBinaryDigest(bin)
	if err != nil {
		t.Fatal(err)
	}
	state := &store.InstanceState{ID: "bin", HostBinary: resolved, HostBinaryDigest: digest}
	if err := verifyHostBinary(state); err != nil {
		t.Fatalf("matching record: %v", err)
	}
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho swapped\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	err = verifyHostBinary(state)
	if err == nil || !strings.Contains(err.Error(), "changed since the run recorded it") ||
		!strings.Contains(err.Error(), digest) || !strings.Contains(err.Error(), fileDigest(t, bin)) {
		t.Fatalf("a changed binary: %v", err)
	}
	if err := os.Remove(bin); err != nil {
		t.Fatal(err)
	}
	if err := verifyHostBinary(state); err == nil || !strings.Contains(err.Error(), "no such file") {
		t.Fatalf("a removed binary: %v", err)
	}
}
