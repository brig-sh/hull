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
	"fmt"
	"path/filepath"
	"strings"

	"github.com/urfave/cli/v3"
)

// The flags only a macOS process instance takes.

func allowLoopbackPortFlag() cli.Flag {
	return &cli.IntSliceFlag{
		Name: "allow-loopback-port",
		Usage: "with --isolation process: allow outbound TCP to this loopback port (repeatable); " +
			"without it the process has no IP network at all",
	}
}

func volumeFlag() cli.Flag {
	return &cli.StringSliceFlag{
		Name:    "volume",
		Aliases: []string{"v"},
		Usage: "with --isolation process: a host directory the process may use at its own path, " +
			"/path or /path:ro; there is no chroot, so a destination that differs from the source " +
			"is refused (repeatable)",
	}
}

// parseVolumeSpec reads one -v value: /p, /p:ro, /p:rw, /p:/p, /p:/p:ro or
// /p:/p:rw. A process instance sees the host's filesystem at the host's paths,
// so a destination is accepted only when it is the source; anything else
// would promise a mount that never happens.
func parseVolumeSpec(spec string) (host string, ro bool, err error) {
	parts := strings.Split(spec, ":")
	host = parts[0]
	if host == "" || !filepath.IsAbs(host) {
		return "", false, fmt.Errorf("-v %s: the host path must be absolute", spec)
	}
	host = filepath.Clean(host)
	var dest, mode string
	switch len(parts) {
	case 1:
	case 2:
		if parts[1] == "ro" || parts[1] == "rw" {
			mode = parts[1]
		} else if filepath.IsAbs(parts[1]) {
			dest = parts[1]
		} else {
			return "", false, fmt.Errorf("-v %s: unknown mode %q; want ro or rw", spec, parts[1])
		}
	case 3:
		dest, mode = parts[1], parts[2]
		if mode != "ro" && mode != "rw" {
			return "", false, fmt.Errorf("-v %s: unknown mode %q; want ro or rw", spec, mode)
		}
	default:
		return "", false, fmt.Errorf("-v %s: want /path, /path:ro or /path:/path:ro", spec)
	}
	if dest != "" && filepath.Clean(dest) != host {
		return "", false, fmt.Errorf("-v %s: process isolation has no chroot, so a volume keeps its host path; "+
			"write -v /path or -v /path:/path", spec)
	}
	return host, mode == "ro", nil
}

// refusesProcess is the error of a command that runs only microVM instances,
// given one run with --isolation process.
func refusesProcess(command string) error {
	return fmt.Errorf("hull %s runs only microVM instances; this instance was run with --isolation process", command)
}
