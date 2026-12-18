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
	"runtime"
	"strings"

	"github.com/brig-sh/hull/internal/isolation"
	"github.com/brig-sh/hull/pkg/store"
	"github.com/urfave/cli/v3"
)

// The isolation flags run registers on every OS.

func isolationFlag() cli.Flag {
	return &cli.StringFlag{
		Name:  "isolation",
		Value: isolation.MicroVM,
		Usage: "'microvm' (default) boots the image as a VM; 'process' runs it as a sandboxed process " +
			"on the host kernel (see docs/process-isolation.md)",
	}
}

func execHostFlag() cli.Flag {
	return &cli.StringFlag{
		Name: "exec-host",
		Usage: "with --isolation process: run this host binary under the instance's sandbox. On macOS and " +
			"Windows it runs instead of an image, in place. On Linux it runs inside the image, which is " +
			"still the first argument, from a read-only bind of the binary alone at the same path. hull " +
			"checks the binary's recorded sha256 at the start and at every exec; put -- before its arguments. " +
			"With --idle the binary is bound and pinned but not run, and hull exec runs it",
	}
}

func execHostDirFlag() cli.Flag {
	return &cli.StringFlag{
		Name: "exec-host-dir",
		Usage: "Linux only, with --exec-host: bind this directory, which must hold the binary, read-only at " +
			"the same path instead of the binary alone. Refused when it is /, a system directory or under " +
			"one, is, holds or is under a user's home directory, or overlaps hull's or containerd's state",
	}
}

// The --init modes. auto picks hull's init when it can run, and none
// otherwise; it never picks urunit.
const (
	initAuto   = "auto"
	initURunit = "urunit"
	initHull   = "hull"
	initNone   = "none"
)

func initFlag() cli.Flag {
	return &cli.StringFlag{
		Name:  "init",
		Value: initAuto,
		Usage: "with --isolation process: the instance's first process, auto|urunit|hull|none. " +
			"hull's init reaps, forwards signals and keeps a run with no command up; " +
			"auto picks it when it can run, and none otherwise",
	}
}

func idleFlag() cli.Flag {
	return &cli.BoolFlag{
		Name: "idle",
		Usage: "with --isolation process: run hull's init with no command, ignoring the image's entrypoint " +
			"and cmd. The instance idles until it is stopped, and hull exec runs in it. With --exec-host " +
			"the binary is bound and pinned as for a run, and runs only through hull exec",
	}
}

// execHostInImage says whether an --exec-host binary runs inside the image,
// which is then still the run's first argument: on Linux. On macOS and
// Windows the binary runs in place of an image, and every argument is the
// binary's.
const execHostInImage = runtime.GOOS == "linux"

// checkIdle refuses --idle in a run whose init would not idle: one with a
// command after the image, or with arguments for an --exec-host binary, and
// one whose --init is neither auto nor hull, since only hull's init runs
// without a command. An --exec-host binary is bound and pinned as without
// --idle, and runs only through hull exec. That --idle needs --isolation
// process is checked with the other process flags.
func checkIdle(cmd *cli.Command) error {
	if !cmd.Bool("idle") {
		return nil
	}
	args := cmd.Args()
	switch {
	case cmd.String("exec-host") != "" && !execHostInImage && args.Len() > 0:
		return fmt.Errorf("--idle runs no command, and the run gives the --exec-host binary arguments: %s; "+
			"an --exec-host run on macOS and Windows names no image", strings.Join(args.Slice(), " "))
	case args.Len() > 1:
		return fmt.Errorf("--idle runs no command, and the run gives one after the image: %s",
			strings.Join(args.Tail(), " "))
	}
	if mode := cmd.String("init"); mode == initNone || mode == initURunit {
		return fmt.Errorf("--idle needs hull's init, the one init that runs without a command, and --init %s "+
			"does not run it", mode)
	}
	return nil
}

// parseInitMode reads an --init value.
func parseInitMode(s string) (string, error) {
	switch s {
	case initAuto, initURunit, initHull, initNone:
		return s, nil
	}
	return "", fmt.Errorf("invalid --init %q, expected auto, urunit, hull or none", s)
}

// recordedIsolation reads the isolation state was run with. A record from
// before the field is a microVM; one this hull does not know is an error
// naming the instance, so no command acts on it as something it is not.
func recordedIsolation(state *store.InstanceState) (string, error) {
	iso, err := isolation.OfRecord(state.Isolation)
	if err != nil {
		return "", fmt.Errorf("instance %s: %w", state.ID, err)
	}
	return iso, nil
}
