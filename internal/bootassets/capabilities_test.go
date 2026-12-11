// Copyright (c) 2026, NOFire AI
// SPDX-License-Identifier: Apache-2.0

package bootassets

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// writeBundleInfo creates a temporary directory with a bundle.json file
// containing the given contents. It returns the path to the temporary directory.
func writeBundleInfo(t *testing.T, contents string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, BundleInfoName), []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestHasCapabilityFindsListedCapability checks that HasCapability correctly
// identifies a capability listed in the bundle.json.
func TestHasCapabilityFindsListedCapability(t *testing.T) {
	dir := writeBundleInfo(t, `{"version":"0.4.0","capabilities":["other","rlimits"]}`)
	ok, version, err := HasCapability(dir, CapabilityRlimits)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatalf("HasCapability(%q) = false, want true", CapabilityRlimits)
	}
	if version != "0.4.0" {
		t.Fatalf("version = %q, want 0.4.0", version)
	}
}

// TestHasCapabilityReportsUnlistedCapability checks that HasCapability correctly
// identifies a capability not listed in the bundle.json.
func TestHasCapabilityReportsUnlistedCapability(t *testing.T) {
	dir := writeBundleInfo(t, `{"version":"0.3.1","capabilities":["other"]}`)
	ok, version, err := HasCapability(dir, CapabilityRlimits)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("HasCapability = true for a bundle that does not list it")
	}
	if version != "0.3.1" {
		t.Fatalf("version = %q, want 0.3.1", version)
	}
}

// TestHasCapabilityWithoutCapabilitiesField checks that HasCapability correctly
// identifies a bundle.json with no "capabilities" field at all.
func TestHasCapabilityWithoutCapabilitiesField(t *testing.T) {
	dir := writeBundleInfo(t, `{"version":"0.3.0","urunc":"abc123","urunit":"def456"}`)
	ok, version, err := HasCapability(dir, CapabilityRlimits)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("HasCapability = true for a bundle.json with no capabilities")
	}
	if version != "0.3.0" {
		t.Fatalf("version = %q, want 0.3.0", version)
	}
}

// TestHasCapabilityMatchesExactly checks that HasCapability only matches the
// exact capability name.
func TestHasCapabilityMatchesExactly(t *testing.T) {
	dir := writeBundleInfo(t, `{"version":"0.4.0","capabilities":["rlimit","RLIMITS","rlimits-v2"]}`)
	ok, _, err := HasCapability(dir, CapabilityRlimits)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("HasCapability matched a name that is not exactly " + CapabilityRlimits)
	}
}

// TestHasCapabilityWithoutBundleInfo checks that HasCapability correctly
// identifies a missing bundle.json.
func TestHasCapabilityWithoutBundleInfo(t *testing.T) {
	ok, version, err := HasCapability(t.TempDir(), CapabilityRlimits)
	if !errors.Is(err, ErrNoBundleInfo) {
		t.Fatalf("err = %v, want ErrNoBundleInfo", err)
	}
	if ok || version != "" {
		t.Fatalf("got (%v, %q), want (false, \"\") with ErrNoBundleInfo", ok, version)
	}
}

// TestHasCapabilityRejectsMalformedBundleInfo checks that HasCapability
// correctly identifies a malformed bundle.json.
func TestHasCapabilityRejectsMalformedBundleInfo(t *testing.T) {
	dir := writeBundleInfo(t, `{"version":"0.4.0","capabilities":"rlimits"}`)
	ok, _, err := HasCapability(dir, CapabilityRlimits)
	if err == nil {
		t.Fatal("HasCapability accepted capabilities as a string, want a parse error")
	}
	if errors.Is(err, ErrNoBundleInfo) {
		t.Fatal("a malformed bundle.json reported as missing")
	}
	if ok {
		t.Fatal("HasCapability = true despite an error")
	}

	dir = writeBundleInfo(t, `not json`)
	if _, _, err := HasCapability(dir, CapabilityRlimits); err == nil || errors.Is(err, ErrNoBundleInfo) {
		t.Fatalf("err = %v, want a parse error", err)
	}
}

// TestHasCapabilityReportsUnreadableBundleInfo checks that HasCapability
// correctly identifies a bundle.json that cannot be read.
func TestHasCapabilityReportsUnreadableBundleInfo(t *testing.T) {
	dir := t.TempDir()
	// Put a directory where the file should be
	if err := os.Mkdir(filepath.Join(dir, BundleInfoName), 0o755); err != nil {
		t.Fatal(err)
	}
	_, _, err := HasCapability(dir, CapabilityRlimits)
	if err == nil || errors.Is(err, ErrNoBundleInfo) {
		t.Fatalf("err = %v, want a read error", err)
	}
}
