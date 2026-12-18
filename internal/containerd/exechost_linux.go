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
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// ExecHost is a host binary a process instance runs inside its image.
type ExecHost struct {
	// Path is the binary's real absolute path, which is also its path in
	// the container.
	Path string
	// Digest is the binary's digest as the run read it, "sha256:<hex>".
	Digest string
	// Dir, when not "", is the real path of a directory that holds the
	// binary, from --exec-host-dir. The instance gets Dir read-only at the
	// same path. When "", it gets the binary alone.
	Dir string
}

// LabelExecHost is the label that records the path of a process instance's
// --exec-host binary.
const LabelExecHost = "sh.brig.hull/exec-host"

// LabelExecHostDir is the label that records the --exec-host-dir directory
// of a process instance, when it has one.
const LabelExecHostDir = "sh.brig.hull/exec-host-dir"

// LabelExecHostDigest is the label that records the digest of a process
// instance's --exec-host binary, "sha256:<hex>".
const LabelExecHostDigest = "sh.brig.hull/exec-host-sha256"

// ErrExecHostChanged is the error VerifyExecHost wraps when the binary no
// longer has the digest the run recorded.
var ErrExecHostChanged = errors.New("changed since the run recorded it")

// HostBinaryDigest returns the real path of the host binary at path and its
// digest, "sha256:<hex>". path must be absolute, and name a regular file
// with an exec bit.
func HostBinaryDigest(path string) (realPath, digest string, err error) {
	if !filepath.IsAbs(path) {
		return "", "", fmt.Errorf("--exec-host %s: give an absolute path", path)
	}
	realPath, err = filepath.EvalSymlinks(path)
	if err != nil {
		return "", "", fmt.Errorf("--exec-host %s: %w", path, err)
	}
	digest, err = binaryDigest(realPath)
	if err != nil {
		return "", "", fmt.Errorf("--exec-host %s: %w", path, err)
	}
	return realPath, digest, nil
}

// binaryDigest returns the digest of the executable regular file at path.
// The mode comes from the open file the digest is read from, so the two
// describe the same file.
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
	_, err = io.Copy(h, f)
	if err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

// VerifyExecHost checks the --exec-host binary of instance id against the
// digest its labels record. An instance without the label passes.
//
// The instance has the binary, or its --exec-host-dir directory, read-only,
// so a change means something outside the instance changed it.
func VerifyExecHost(id string, labels map[string]string) error {
	path := labels[LabelExecHost]
	if path == "" {
		return nil
	}
	recorded := labels[LabelExecHostDigest]
	digest, err := binaryDigest(path)
	if err != nil {
		return fmt.Errorf("instance %s: --exec-host %s: %w", id, path, err)
	}
	if digest != recorded {
		return fmt.Errorf("instance %s: --exec-host %s %w (sha256 %s, recorded %s)",
			id, path, ErrExecHostChanged, digest, recorded)
	}
	return nil
}
