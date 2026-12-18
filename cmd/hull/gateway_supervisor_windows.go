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
	"time"

	"github.com/urfave/cli/v3"
)

// supervisorPollInterval is the default of network-gateway's
// --supervise-interval.
const supervisorPollInterval = 2 * time.Second

// supervisor is the project supervision of `network-gateway --project`.
// Compose is not ported to Windows, so there is no project to supervise and
// newProjectSupervisor never returns one; the methods exist because the
// gateway's code is shared with the other builds, and say so if reached.
type supervisor struct {
	interval time.Duration
}

func newProjectSupervisor(_ *cli.Command, _ string, _ time.Duration) (*supervisor, error) {
	return nil, errNotPorted("hull network-gateway --project (compose supervision)")
}

func (s *supervisor) run(context.Context) { panicNotPorted("compose supervision") }

func (s *supervisor) killInFlight() { panicNotPorted("compose supervision") }
