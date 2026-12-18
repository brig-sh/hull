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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/brig-sh/hull/internal/appcontainer"
	"github.com/brig-sh/hull/pkg/store"
)

// hostBinaryDigest resolves the --exec-host binary to its real path and
// returns that with its digest, "sha256:<hex>". The path must be absolute,
// name a regular .exe or .com file, and hold no link: a link the user could
// repoint would run another binary than the one checked.
func hostBinaryDigest(path string) (realPath, digest string, err error) {
	if !appcontainer.IsAbs(path) {
		return "", "", fmt.Errorf("--exec-host %s: give an absolute path, with its drive", path)
	}
	clean := filepath.Clean(path)
	clean, err = linkFreePath(clean)
	if err != nil {
		return "", "", fmt.Errorf("--exec-host %s: %w", path, err)
	}
	switch strings.ToLower(filepath.Ext(clean)) {
	case ".exe", ".com":
	default:
		return "", "", fmt.Errorf("--exec-host %s: not an .exe or .com file", path)
	}
	digest, err = binaryDigest(clean)
	if err != nil {
		return "", "", fmt.Errorf("--exec-host %s: %w", path, err)
	}
	return clean, digest, nil
}

// binaryDigest returns the digest of the regular file at path.
func binaryDigest(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() {
		return "", errors.New("not a regular file")
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

// verifyHostBinary checks that the --exec-host binary is still the one the
// run recorded, before a start or an exec. The instance cannot write it or
// its directory (see appcontainer.Plan), so a change came from outside.
func verifyHostBinary(state *store.InstanceState) error {
	if state.HostBinary == "" {
		return nil
	}
	digest, err := binaryDigest(state.HostBinary)
	if err != nil {
		return fmt.Errorf("--exec-host %s: %w", state.HostBinary, err)
	}
	if digest != state.HostBinaryDigest {
		return fmt.Errorf("--exec-host %s changed since the run recorded it (sha256 %s, recorded %s)",
			state.HostBinary, digest, state.HostBinaryDigest)
	}
	return nil
}
