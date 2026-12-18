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
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/brig-sh/hull/internal/buildinfo"
	"github.com/brig-sh/hull/internal/procinit"
	"github.com/brig-sh/hull/pkg/store"
	"github.com/sirupsen/logrus"
	"github.com/urfave/cli/v3"
)

// On Windows hull has the macOS shape: it owns an image and instance store
// and will spawn hvi on the Windows Hypervisor Platform itself. The port is
// in progress, and every command it does not have yet is registered and
// fails with its name; see notported_windows.go.

var (
	build = buildinfo.Read()
	log   = logrus.WithField("subsystem", "hull")
)

func main() {
	// hull's init starts here, before the CLI, the store or telemetry does;
	// see internal/procinit.
	if len(os.Args) > 1 && os.Args[1] == procinit.CommandName {
		os.Exit(procinit.Main(os.Args[2:]))
	}
	defer func() {
		if r := recover(); r != nil {
			if np, ok := r.(notPortedPanic); ok {
				fatal(np.error)
			}
			panic(r)
		}
	}()
	if err := newApp().Run(context.Background(), os.Args); err != nil {
		fatal(err)
	}
}

// newApp builds the command tree. It is separate from main so tests can run
// a command the way a user would, through the root's flags.
func newApp() *cli.Command {
	return &cli.Command{
		Name:    "hull",
		Usage:   "run OCI images as microVMs on the Windows Hypervisor Platform",
		Version: build.String(),
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name:  "debug",
				Usage: "enable debug logging",
			},
			&cli.StringFlag{
				Name:  "store-dir",
				Value: defaultStoreDir(),
				Usage: "directory for storing images and instance state",
			},
			// The telemetry flags of the macOS build, kept so a script
			// that passes them learns why they do nothing here.
			&cli.BoolFlag{
				Name:  "unattended",
				Usage: "macOS only: telemetry is not built on Windows",
			},
			&cli.BoolFlag{
				Name:  "dnt",
				Usage: "macOS only: telemetry is not built on Windows",
			},
		},
		Before: func(_ context.Context, cmd *cli.Command) (context.Context, error) {
			if cmd.Bool("debug") {
				logrus.SetLevel(logrus.DebugLevel)
			}
			for _, name := range []string{"unattended", "dnt"} {
				if cmd.IsSet(name) {
					return nil, errNotPorted("telemetry (--" + name + ")")
				}
			}
			return nil, nil
		},
		Commands: []*cli.Command{
			pullCommand(),
			runCommand(),
			execCommand(),
			psCommand(),
			stopCommand(),
			notPortedCommand("checkpoint", "checkpoint a running Vz instance"),
			notPortedCommand("restore", "restore a stopped Vz instance from its checkpoint"),
			rmCommand(),
			logsCommand(),
			inspectCommand(),
			imagesCommand(),
			rmiCommand(),
			notPortedCommand("prune", "remove images and pull leftovers nothing needs"),
			assetsCommand(),
			notPortedCommand("store", "manage the volume the store lives on"),
			notPortedCommand("compose", "run multi-service compose files"),
			networkGatewayCommand(),
			notPortedCommand("telemetry", "control anonymous usage and crash telemetry"),
			versionCommand(),
			ctrlEventCommand(),
			relayCommand(),
			processHostCommand(),
		},
	}
}

// globalStore opens the store --store-dir names. There is no volume to
// mount first, unlike macOS: NTFS is case-insensitive too, but on Windows
// the image layers are never unpacked onto it, so names that differ only
// by case never meet in the store.
func globalStore(cmd *cli.Command) (*store.Store, error) {
	storeDir := cmd.String("store-dir")
	if storeDir == "" {
		return nil, errNoStoreDir
	}
	return store.New(storeDir)
}

// errNoStoreDir is the error for a command that needs a store when
// --store-dir is empty, which it is by default only without %LOCALAPPDATA%.
var errNoStoreDir = errors.New("no store: %LOCALAPPDATA% is not an absolute path, so pass --store-dir")

// defaultStoreDir is where the store lives when --store-dir says nothing:
// %LOCALAPPDATA%\hull\store, or nothing when that is not an absolute path.
func defaultStoreDir() string {
	local := os.Getenv("LOCALAPPDATA")
	if !filepath.IsAbs(local) {
		return ""
	}
	return filepath.Join(local, "hull", "store")
}

func fatal(err error) {
	fmt.Fprintf(os.Stderr, "error: %v\n", err)
	os.Exit(1)
}
