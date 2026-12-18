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

//go:build linux

package main

import "github.com/urfave/cli/v3"

// The flags only a process instance on Linux takes.

func usernsFlag() cli.Flag {
	return &cli.StringFlag{
		Name:  "userns",
		Value: "auto",
		Usage: "with --isolation process: run in a user namespace that maps the container's ids to the " +
			"invoking user's subordinate range, auto|on|off. auto uses one when the host can and says so " +
			"when it cannot; on refuses a run the host cannot map",
	}
}
