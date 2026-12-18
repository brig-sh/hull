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
	"time"

	"github.com/brig-sh/hull/pkg/store"
)

// Telemetry is not built into the Windows binary in this round: cmd/hull
// does not import pkg/telemetry on Windows, `hull telemetry` and the
// --unattended and --dnt flags fail as not ported, and nothing is sent.
// The hooks the shared command files call are here, and do nothing, which
// is what telemetry that is not built does.

// sendEndOnce would report the end of an instance's run. The macOS one
// also records on the instance that it did, which a build that sends
// nothing has no reason to.
func sendEndOnce(*store.Store, *store.InstanceState) {}

// sendCommandEvent would report the outcome of a command.
func sendCommandEvent(string, string) {}

// vcpusFromCmdLine would read the vCPU count off a VMM command line for the
// metrics sampler. Nothing samples, so it reports none.
func vcpusFromCmdLine([]string) int { return 0 }

// startVMMMetricsSampler would sample the VM an exec session is attached
// to. It starts nothing, and its stop does nothing.
func startVMMMetricsSampler(int, string, int, time.Time, string) (stop func()) {
	return func() {}
}
