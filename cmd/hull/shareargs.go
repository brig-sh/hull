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

package main

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// splitShareSpec pulls the optional access mode off a share and returns what
// is left of it. Both flags come through here, so each carries its own name:
// an error naming a flag the caller did not pass sends them looking in the
// wrong place.
func splitShareSpec(flag, spec string) ([]string, bool, error) {
	parts := strings.Split(spec, ":")
	if len(parts) != 3 {
		return parts, false, nil
	}
	switch parts[2] {
	case "ro":
		return parts[:2], true, nil
	case "rw":
		return parts[:2], false, nil
	}
	return nil, false, fmt.Errorf("invalid %s mode %q in %q (want ro or rw)", flag, parts[2], spec)
}

// windowsShareForm is the syntax of --shared-dir on Windows, for the help
// text and the errors.
const windowsShareForm = `C:\host\path:/guest/path[:ro|rw]`

// splitWindowsShareSpec splits a Windows --shared-dir into its host path,
// guest path and access mode. The pieces are separated by ':', and a drive
// letter has one, so the split is by rule rather than by counting colons:
//
//   - A trailing ':ro' or ':rw' is the mode. A last ':' followed by anything
//     other than '/' is taken to be one, and an unknown mode is an error.
//   - A ':' at index 1 after a single ASCII letter is a drive prefix and
//     never a separator. So 'C:/work' and 'C:\work' are a host path with no
//     guest path, and a relative directory named with one letter has to be
//     written '.\a', or 'a:/w' is read as drive a.
//   - The rest is split at the last other ':' that is followed by '/', which
//     starts the guest path. A guest path is a Linux path, so it starts with
//     '/', and a host path has no ':' beyond its drive prefix.
//
// The guest path is checked here, so a share over the guest's root fails
// the same wherever it is parsed. Whether the host path exists is not: that
// takes the file system, and this function does not touch it.
//
// flag names the flag the spec came from, as splitShareSpec's does.
func splitWindowsShareSpec(flag, spec string) (host, guest string, readOnly bool, err error) {
	rest := spec
	if i := strings.LastIndex(rest, ":"); i > 0 && !isDriveColon(rest, i) && !strings.HasPrefix(rest[i+1:], "/") {
		switch mode := rest[i+1:]; mode {
		case "ro":
			readOnly = true
		case "rw":
		default:
			return "", "", false, fmt.Errorf("invalid %s mode %q in %q (want ro or rw)", flag, mode, spec)
		}
		rest = rest[:i]
	}
	sep := -1
	for i := len(rest) - 1; i >= 0; i-- {
		if rest[i] == ':' && !isDriveColon(rest, i) && strings.HasPrefix(rest[i+1:], "/") {
			sep = i
			break
		}
	}
	if sep < 0 {
		return "", "", false, fmt.Errorf("invalid %s %q: no guest path; the form is %s", flag, spec, windowsShareForm)
	}
	host, guest = rest[:sep], rest[sep+1:]
	if host == "" {
		return "", "", false, fmt.Errorf("invalid %s %q: no host path; the form is %s", flag, spec, windowsShareForm)
	}
	for i := 0; i < len(host); i++ {
		if host[i] == ':' && !isDriveColon(host, i) {
			return "", "", false, fmt.Errorf("invalid %s %q: the host path %q has a ':' that is not "+
				"the drive's; ':' separates the host path from the guest path, so a host path cannot contain one",
				flag, spec, host)
		}
	}
	if err := validateGuestPath(guest); err != nil {
		return "", "", false, fmt.Errorf("invalid %s %q: %w", flag, spec, err)
	}
	return host, guest, readOnly, nil
}

// isDriveColon reports whether s[i] is the colon of a drive prefix: the
// second character, after one ASCII letter.
func isDriveColon(s string, i int) bool {
	if i != 1 {
		return false
	}
	c := s[0]
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// resolveShareHost returns the directory a --shared-dir's host path names,
// with ~ expanded, or why it cannot be shared.
func resolveShareHost(hostPath string) (string, error) {
	if !strings.HasPrefix(hostPath, "/") && !strings.HasPrefix(hostPath, ".") && !strings.HasPrefix(hostPath, "~") {
		return "", fmt.Errorf("named volumes are not supported (%q): only bind mounts of host paths", hostPath)
	}
	if strings.HasPrefix(hostPath, "~") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("failed to expand home directory: %w", err)
		}
		hostPath = filepath.Join(home, hostPath[1:])
	}
	info, err := os.Stat(hostPath)
	if err != nil {
		return "", fmt.Errorf("shared directory not found: %s", hostPath)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s is a file: file bind mounts are not supported (virtiofs/9p share directories)", hostPath)
	}
	return hostPath, nil
}

func validateGuestPath(guestPath string) error {
	if !strings.HasPrefix(guestPath, "/") {
		return fmt.Errorf("guest path %q must be absolute", guestPath)
	}
	// A share mounted over / would hide the guest's whole root, as docker
	// refuses a mount whose destination is /.
	if path.Clean(guestPath) == "/" {
		return fmt.Errorf("guest path %q is the guest's root, which a share cannot replace", guestPath)
	}
	return nil
}

// claimGuestPath records guestPath in taken, and refuses one an earlier
// share of the run took: the later mount would hide the earlier, which
// docker refuses as a duplicate mount point. Paths are compared clean, so
// /mnt and /mnt/ are one.
func claimGuestPath(taken map[string]bool, guestPath string) error {
	path := path.Clean(guestPath)
	if taken[path] {
		return fmt.Errorf("guest path %s is shared twice: two shares cannot be mounted at one path", path)
	}
	taken[path] = true
	return nil
}
