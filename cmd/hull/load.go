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
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/brig-sh/hull/pkg/ociclient"
	"github.com/urfave/cli/v3"
	"golang.org/x/term"
)

func loadCommand() *cli.Command {
	return &cli.Command{
		Name:      "load",
		Usage:     "load an image from a `docker save` archive into the store; with no ARCHIVE or -, read it from stdin",
		ArgsUsage: "[ARCHIVE|-]",
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:  "tag",
				Usage: "reference to store the image under, which run then finds it by (default: the archive's only tag)",
			},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			return loadImage(cmd)
		},
	}
}

func loadImage(cmd *cli.Command) error {
	if cmd.Args().Len() > 1 {
		return errors.New("at most one archive path, or - for stdin")
	}
	path := cmd.Args().First()
	label := path
	if path == "" || path == "-" {
		label = "stdin"
		if term.IsTerminal(int(os.Stdin.Fd())) {
			return errors.New("no archive given and stdin is a terminal; pipe one in: docker save IMAGE | hull load")
		}
		spooled, err := spoolStdin()
		if err != nil {
			return err
		}
		defer func() { _ = os.Remove(spooled) }()
		path = spooled
	}

	s, err := globalStore(cmd)
	if err != nil {
		return err
	}
	client := ociclient.New(s)
	client.InstanceLive = instanceMayHaveVMM

	fmt.Printf("Loading %s...\n", label)
	result, err := client.LoadTarball(path, cmd.String("tag"))
	if err != nil {
		return err
	}

	fmt.Printf("Successfully loaded image\n")
	fmt.Printf("Digest: %s\n", result.Digest)
	fmt.Printf("Size: %d bytes\n", result.Size)

	return writeLabels(os.Stdout, result.Labels)
}

// spoolStdin copies stdin to a temp file: the archive reader seeks, reopening
// the archive once per blob, which a pipe cannot do.
func spoolStdin() (string, error) {
	f, err := os.CreateTemp("", "hull-load-*.tar")
	if err != nil {
		return "", fmt.Errorf("failed to create a temp file for stdin: %w", err)
	}
	_, copyErr := io.Copy(f, os.Stdin)
	closeErr := f.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		_ = os.Remove(f.Name())
		return "", fmt.Errorf("failed to read the archive from stdin: %w", err)
	}
	return f.Name(), nil
}
