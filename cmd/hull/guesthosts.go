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

//go:build darwin || windows

package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"syscall"
)

// errImagePlantedPath marks a containment refusal: a file hull was about to
// write into, read out of, or boot from an unpacked image turned out to lead
// somewhere else on the host.
//
// The entry being there is not a bug in the extractor. pkg/ociclient/unpack.go
// preserves absolute symlinks on purpose -- real images need them
// ("usr/bin/awk -> /etc/alternatives/awk") -- and its own os.Root refuses to
// traverse one, so nothing the extractor writes can leave the rootfs. What that
// argument does not cover is hull's own host-side writers here in cmd/hull,
// which used filepath.Join and plain os.WriteFile: an image shipping
// "urunit.conf" as a symlink to a file in the caller's home had hull truncate
// and rewrite that file, with content the image largely chose
// (the urunit config embeds the image's own environment).
//
// This is a refusal, not an I/O error, and callers must not carry on past it:
// continuing means an image aimed hull at a host path and hull said nothing.
// They test for it with errors.Is so a planted path is distinguishable from a
// full disk or a read-only store.
var errImagePlantedPath = errors.New("the image planted a path that leads out of the rootfs")

// rootfsRefusal labels what an os.Root operation on an unpacked image returned,
// separating containment from ordinary failure.
//
// os.Root reports every genuine filesystem failure as a syscall errno (ENOENT,
// EACCES, ENOSPC). Containment is the one refusal it synthesises itself -- an
// unexported "path escapes from parent" with no errno behind it -- so a
// PathError with no errno inside is the kernel-backed walk telling us this name
// leaves the rootfs. The original error is kept wrapped either way, so
// errors.Is(err, os.ErrNotExist) still works for callers that treat a missing
// file as normal.
func rootfsRefusal(op, entry string, err error) error {
	var pathErr *os.PathError
	var errno syscall.Errno
	if errors.As(err, &pathErr) && !errors.As(pathErr.Err, &errno) {
		return fmt.Errorf("refusing to %s %q in the image rootfs: %w: %w",
			op, entry, errImagePlantedPath, err)
	}
	return fmt.Errorf("failed to %s %q in the image rootfs: %w", op, entry, err)
}

// readFromRootfs reads one of the image's own files, through the same os.Root
// containment as writeIntoRootfs. A read matters as much as a write here:
// hull copies /etc/hosts out of the rootfs and into guest-visible metadata, so
// an image that ships it as a symlink to a host file would have hull hand that
// file's contents to the guest.
//
// An empty rootfsDir means the caller has no metadata source for this instance
// and is reported as a missing file, which is how the plain os.ReadFile this
// replaces behaved for a path that did not exist.
func readFromRootfs(rootfsDir, name string) ([]byte, error) {
	if rootfsDir == "" {
		return nil, fmt.Errorf("no image rootfs to read %q from: %w", name, os.ErrNotExist)
	}
	root, err := os.OpenRoot(rootfsDir)
	if err != nil {
		return nil, fmt.Errorf("failed to open image rootfs %s: %w", rootfsDir, err)
	}
	defer func() { _ = root.Close() }()
	data, err := root.ReadFile(name)
	if err != nil {
		return nil, rootfsRefusal("read", name, err)
	}
	return data, nil
}

// containerHosts builds per-instance metadata without changing its source.
// Vz reads it from the immutable virtiofs lower layer; HVI reads it from the
// instance's APFS clone before that clone is mounted as the writable root.
func containerHosts(rootfsDir string, entries []string) (string, error) {
	var out strings.Builder
	// Read through an os.Root: /etc/hosts is a file the image ships and may be
	// a symlink of its choosing, and following an absolute one would copy a
	// host file -- an ssh key, a shell profile -- into the guest's /etc/hosts.
	// A rootfs of "" means there is no metadata source for this instance.
	if data, err := readFromRootfs(rootfsDir, "etc/hosts"); err == nil {
		out.Write(data)
		if len(data) > 0 && data[len(data)-1] != '\n' {
			out.WriteByte('\n')
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("read container /etc/hosts: %w", err)
	}
	for _, entry := range entries {
		idx := strings.IndexAny(entry, ":=")
		if idx <= 0 || idx == len(entry)-1 {
			return "", fmt.Errorf("invalid --add-host entry %q, expected host:ip", entry)
		}
		host, ip := entry[:idx], entry[idx+1:]
		if net.ParseIP(ip) == nil {
			return "", fmt.Errorf("invalid --add-host entry %q: %q is not an IP address", entry, ip)
		}
		fmt.Fprintf(&out, "%s\t%s\n", ip, host)
	}
	return out.String(), nil
}
