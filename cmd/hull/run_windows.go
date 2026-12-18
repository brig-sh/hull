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
	"context"

	"github.com/brig-sh/hull/pkg/ociclient"
	"github.com/urfave/cli/v3"
)

// runCommand is `hull run` on Windows, where hull boots the image on hvi
// and the Windows Hypervisor Platform. The flags are the ones a Windows
// run takes; booting is not ported yet, so every run fails with that.
//
// The macOS flags that have no meaning here are still accepted, hidden, so
// a script that passes one learns which, rather than that it is unknown.
func runCommand() *cli.Command {
	return &cli.Command{
		Name:  "run",
		Usage: "create and run a microVM (not ported to Windows yet)",
		// urfave/cli splits a slice flag's value on commas unless told not
		// to, and docker does not split one. A comma belongs to the value,
		// as in --env NO_PROXY=a,b or an annotation's value.
		DisableSliceFlagSeparator: true,
		Flags: append([]cli.Flag{
			&cli.BoolFlag{
				Name:    "detach",
				Aliases: []string{"d"},
				Usage:   "run in background",
			},
			&cli.StringFlag{
				Name:  "net",
				Value: "none",
				Usage: "network mode: 'none' (default), or 'shared' with --gateway-sock",
			},
			pullFlag(),
			memFlag(),
			cpusFlag(),
			nameFlag(),
			sharedDirFlag(),
			&cli.StringFlag{
				Name:  "hypervisor",
				Usage: "hypervisor backend: only 'hvi' on Windows (default: hvi)",
			},
			annotationFlag(),
			&cli.BoolFlag{
				Name:  "no-boot-assets",
				Usage: "do not fall back to the published boot assets when the image carries no kernel",
			},
			envFlag(),
			&cli.StringSliceFlag{
				Name:  "add-host",
				Usage: "add an entry to the guest's /etc/hosts (host:ip, repeatable)",
			},
			&cli.IntFlag{
				Name:  "stop-grace",
				Value: 10,
				Usage: "seconds hull stop waits for the guest to shut down before it terminates hvi",
			},
			&cli.BoolFlag{
				Name:  "wait-ip",
				Usage: "with --detach and a gateway, wait to check the guest took the address it was given",
			},
			&cli.StringFlag{
				Name:  "gateway-sock",
				Usage: "join the user-mode network gateway at this control socket",
			},
			&cli.StringFlag{
				Name:  "gateway-cidr",
				Usage: "static guest CIDR on the gateway subnet, e.g. 10.87.0.10/24 (requires --gateway-sock)",
			},
			&cli.StringFlag{
				Name:  "platform",
				Value: ociclient.DefaultPlatform,
				Usage: "image platform to pull",
			},
		}, macOSOnlyRunFlags()...),
		Action: func(_ context.Context, cmd *cli.Command) error {
			for _, name := range macOSOnlyRunFlagNames {
				if cmd.IsSet(name) {
					return errNotPorted("hull run --" + name)
				}
			}
			if h := cmd.String("hypervisor"); h != "" && h != "hvi" {
				return errNotPorted("hull run --hypervisor " + h)
			}
			return errNotPorted("hull run")
		},
	}
}

// macOSOnlyRunFlagNames are the run flags of the macOS build that name a
// macOS mechanism: a descriptor passed over exec, the Vz window and Rosetta,
// QEMU, and the choice of how the rootfs is shared.
var macOSOnlyRunFlagNames = []string{"shared-dir-fd", "gui", "gui-title", "rosetta", "qemu-path", "rootfs-type"}

// macOSOnlyRunFlags registers macOSOnlyRunFlagNames, hidden.
func macOSOnlyRunFlags() []cli.Flag {
	var flags []cli.Flag
	for _, name := range macOSOnlyRunFlagNames {
		switch name {
		case "gui", "rosetta":
			flags = append(flags, &cli.BoolFlag{Name: name, Hidden: true, Usage: "macOS only"})
		case "shared-dir-fd":
			flags = append(flags, &cli.StringSliceFlag{Name: name, Hidden: true, Usage: "macOS only"})
		default:
			flags = append(flags, &cli.StringFlag{Name: name, Hidden: true, Usage: "macOS only"})
		}
	}
	return flags
}
