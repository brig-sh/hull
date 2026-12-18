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
	"fmt"

	"github.com/urfave/cli/v3"
)

// errNotPorted is the error for a feature the Windows build does not have
// yet. Each one fails with its name, and none pretends to work.
func errNotPorted(feature string) error {
	return fmt.Errorf("%s is not ported to Windows yet", feature)
}

// notPortedPanic is how a function with no error to return says that what
// it is for is not ported. main turns it into the exit errNotPorted gets.
// Only code that a command not ported yet would reach panics with it.
type notPortedPanic struct{ error }

func panicNotPorted(feature string) {
	panic(notPortedPanic{errNotPorted(feature)})
}

// notPortedCommand is a command the Windows build registers but cannot run
// yet. It takes any arguments, so `hull run -d alpine` reports that hull
// run is not ported rather than that -d is unknown.
func notPortedCommand(name, usage string) *cli.Command {
	return &cli.Command{
		Name:            name,
		Usage:           usage + " (not ported to Windows yet)",
		SkipFlagParsing: true,
		Action: func(context.Context, *cli.Command) error {
			return errNotPorted("hull " + name)
		},
	}
}

// The actions of the commands whose flags and arguments are shared with the
// other builds (psargs.go and the rest), for the commands not ported yet.

const execUserUsage = "run as this guest user (name, uid, or uid:gid); default: the image's configured user"

func execInstance(context.Context, *cli.Command) error { return errNotPorted("hull exec") }
