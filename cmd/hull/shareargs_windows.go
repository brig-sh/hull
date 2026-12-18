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
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// errShareComma is the refusal of a host path with a comma in it. hvi reads
// --fs as a comma-separated option list and has no escape.
func errShareComma(hostPath string) error {
	return fmt.Errorf("host path %q contains ',': hvi takes its --fs options as a comma-separated "+
		"list and has no way to escape a comma in the path", hostPath)
}

// resolveWindowsShareHost returns the absolute directory a --shared-dir's
// host path names, or why it cannot be shared. A drive path or a UNC path is
// taken as given, '~' is the user profile, and a relative path is taken
// against the working directory; a bare name is a docker volume name, which
// hull does not have.
func resolveWindowsShareHost(hostPath string) (string, error) {
	if strings.ContainsRune(hostPath, ',') {
		return "", errShareComma(hostPath)
	}
	if filepath.VolumeName(hostPath) == "" && !strings.ContainsAny(hostPath[:1], `.~\/`) {
		return "", fmt.Errorf("named volumes are not supported (%q): only bind mounts of host paths", hostPath)
	}
	if hostPath == "~" || strings.HasPrefix(hostPath, `~\`) || strings.HasPrefix(hostPath, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("failed to expand home directory: %w", err)
		}
		hostPath = filepath.Join(home, hostPath[1:])
	}
	abs, err := filepath.Abs(hostPath)
	if err != nil {
		return "", fmt.Errorf("cannot resolve shared directory %s: %w", hostPath, err)
	}
	if strings.ContainsRune(abs, ',') {
		return "", errShareComma(abs)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("shared directory not found: %s", abs)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s is a file: file bind mounts are not supported (virtio-fs shares directories)", abs)
	}
	return abs, nil
}

// windowsShares turns the --shared-dir values into the shares of a run. Each
// is checked before anything is created: a guest path may be taken once, and
// every host path must be a directory that exists.
func windowsShares(specs []string) ([]hostShare, error) {
	taken := make(map[string]bool)
	var shares []hostShare
	for i, spec := range specs {
		host, guest, readOnly, err := splitWindowsShareSpec("shared-dir", spec)
		if err != nil {
			return nil, err
		}
		abs, err := resolveWindowsShareHost(host)
		if err != nil {
			return nil, fmt.Errorf("--shared-dir %q: %w", spec, err)
		}
		if err := checkScriptGuestPath(guest); err != nil {
			return nil, fmt.Errorf("--shared-dir %q: %w", spec, err)
		}
		if err := claimGuestPath(taken, guest); err != nil {
			return nil, fmt.Errorf("--shared-dir %q: %w", spec, err)
		}
		shares = append(shares, hostShare{host: abs, guest: guest, tag: shareTag(i), readOnly: readOnly})
	}
	return shares, nil
}
