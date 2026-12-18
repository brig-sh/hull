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
	"strings"

	"github.com/brig-sh/hull/internal/appcontainer"
	"github.com/urfave/cli/v3"
)

// The flags only a process instance on Windows takes.

func allowLoopbackPortFlag() cli.Flag {
	return &cli.IntSliceFlag{
		Name: "allow-loopback-port",
		Usage: "with --isolation process: relay this host loopback TCP port into the AppContainer " +
			"(repeatable); the process reaches it at the address in HULL_LOOPBACK_ADDR, on the same port. " +
			"Without it the process has no network at all",
	}
}

func volumeFlag() cli.Flag {
	return &cli.StringSliceFlag{
		Name:    "volume",
		Aliases: []string{"v"},
		Usage: `with --isolation process: a host directory the process may use at its own path, ` +
			`C:\path, C:\path:ro or C:\path:rw; there is no chroot, so a destination that differs ` +
			`from the source is refused (repeatable)`,
	}
}

// parseVolumeSpec reads one -v value on Windows: C:\p, C:\p:ro, C:\p:rw,
// C:\p:C:\p and C:\p:C:\p:ro. The ':' after a drive letter is the drive's,
// so the value is split on the ':' that is followed by a drive letter and
// ':' again, or by ro or rw at the end. A destination is accepted only when
// it is the source: the process sees the host's paths.
func parseVolumeSpec(spec string) (host string, ro bool, err error) {
	rest := spec
	mode := ""
	for _, m := range []string{":ro", ":rw"} {
		if strings.HasSuffix(strings.ToLower(rest), m) && len(rest) > len(m) {
			mode = m[1:]
			rest = rest[:len(rest)-len(m)]
			break
		}
	}
	host, dest := rest, ""
	// A second path starts at a ':' that follows the first path's drive and
	// is itself followed by a drive letter and ':'.
	for i := 2; i+2 < len(rest); i++ {
		if rest[i] == ':' && isDriveLetter(rest[i+1]) && rest[i+2] == ':' {
			host, dest = rest[:i], rest[i+1:]
			break
		}
	}
	if !appcontainer.IsAbs(host) {
		return "", false, fmt.Errorf("-v %s: the host path must be absolute, with its drive", spec)
	}
	if strings.Contains(host[2:], ":") {
		return "", false, fmt.Errorf("-v %s: unknown mode; want ro or rw", spec)
	}
	if dest != "" && !appcontainer.SamePath(dest, host) {
		return "", false, fmt.Errorf("-v %s: process isolation has no chroot, so a volume keeps its host path; "+
			`write -v C:\path or -v C:\path:C:\path`, spec)
	}
	return appcontainer.Clean(host), mode == "ro", nil
}

func isDriveLetter(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }
