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
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/brig-sh/hull/pkg/store"
)

// hostBinaryDigest resolves the --exec-host binary to its real path and
// returns that with its digest, "sha256:<hex>". It refuses a path that is not
// absolute, and one that is not a regular file with an execute bit.
//
// The mode is read from the open file the digest is read from, so the two
// describe the same file.
func hostBinaryDigest(path string) (realPath, digest string, err error) {
	if realPath, err = resolveHostBinary(path); err != nil {
		return "", "", err
	}
	digest, err = binaryDigest(realPath)
	if err != nil {
		return "", "", fmt.Errorf("--exec-host %s: %w", path, err)
	}
	return realPath, digest, nil
}

// resolveHostBinary is hostBinaryDigest without the digest: the real path of
// an absolute path to an executable regular file.
func resolveHostBinary(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("--exec-host %s: give an absolute path", path)
	}
	realPath, err := realPathUnder(path)
	if err != nil {
		return "", fmt.Errorf("--exec-host %s: %w", path, err)
	}
	fi, err := os.Stat(realPath)
	if err != nil {
		return "", fmt.Errorf("--exec-host %s: %w", path, err)
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm()&0o111 == 0 {
		return "", fmt.Errorf("--exec-host %s: not an executable regular file", path)
	}
	return realPath, nil
}

// binaryDigest returns the digest of the executable regular file at path.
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
	if !fi.Mode().IsRegular() || fi.Mode().Perm()&0o111 == 0 {
		return "", errors.New("not an executable regular file")
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

// verifyHostBinary checks that the --exec-host binary a process instance
// runs is still the one its run recorded, before a start or an exec. The
// instance cannot write the binary or any directory above it (see
// processPolicy), so a change means something outside the instance changed
// it. An instance that runs an image passes.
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
