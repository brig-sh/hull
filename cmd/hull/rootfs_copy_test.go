//go:build darwin

// Copyright (c) 2026, NOFire AI
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// A clone that fails halfway leaves a partial tree at the destination. The
// full copy must replace it, not land inside it as dest/<base>.
func TestCopyRootfsTreeClearsAPartialClone(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "cached-rootfs")
	if err := os.MkdirAll(filepath.Join(target, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "etc", "issue"), []byte("cached\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(base, "instance-rootfs")

	clones := 0
	cp := func(ctx context.Context, args ...string) ([]byte, error) {
		if args[0] != "-c" {
			return runCp(ctx, args...)
		}
		clones++
		// The partial tree holds a read-only directory with an entry in
		// it, as a cut-short clone of a 0555 /usr/bin would.
		partialBin := filepath.Join(dest, "usr", "bin")
		if err := os.MkdirAll(partialBin, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(partialBin, "partial"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(partialBin, 0o555); err != nil {
			t.Fatal(err)
		}
		return []byte("clonefile failed"), errors.New("exit status 1")
	}

	t.Cleanup(func() { _ = os.Chmod(filepath.Join(dest, "usr", "bin"), 0o755) })
	if err := copyRootfsTree(context.Background(), target, dest, cp); err != nil {
		t.Fatal(err)
	}

	if clones != 1 {
		t.Fatalf("clone ran %d times, want 1", clones)
	}
	if _, err := os.Lstat(filepath.Join(dest, filepath.Base(target))); err == nil {
		t.Fatalf("full copy landed inside the partial clone at %s", filepath.Join(dest, filepath.Base(target)))
	} else if !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(dest, "usr")); err == nil {
		t.Fatal("partial clone survived the full copy")
	} else if !os.IsNotExist(err) {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dest, "etc", "issue"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "cached\n" {
		t.Fatalf("copied etc/issue = %q, want %q", got, "cached\n")
	}
}
