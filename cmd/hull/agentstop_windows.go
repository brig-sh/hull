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

// guestSIGTERM is SIGTERM on the guest's Linux.
const guestSIGTERM = 15

// requestVMMStop asks for the end of a running instance, in stages that
// `hull stop` spends its budget on:
//
//  1. The guest agent: an agent session signals the guest's PID 1 with
//     SIGTERM (signalGuestInit), so the guest's init stops its application
//     and powers the machine off. When that succeeds this returns nil and
//     stop gives the guest half of what is left of its budget.
//  2. The console control event (requestConsoleStop), which ends the VM
//     without the guest's knowledge. It is the next step when the agent
//     session fails, and secondVMMStop when the guest did not power off in
//     its half: a PID 1 that sets no SIGTERM handler, such as the shell of
//     an image whose command is bash, never acts on the signal. hvi stops
//     the run and exits on its own, so it releases what it set up for the
//     run, such as the grants of its AppContainer.
//  3. Terminating hvi, which `hull stop` does itself when neither ended it
//     within the budget.
//
// A stop channel in hvi that asks the guest to power off is owed. hvi has
// none on Windows: its only input is the console event. When it has one,
// stage 1 and stage 2 are replaced by a call to it and this file goes.
//
// The known limit of stage 1: the staged urunit lives under /run, so a
// guest whose /run is covered by a share does not have it, and a guest
// whose agent is not up yet has nothing listening. Both fail the session
// and the stop goes on to stage 2.
//
// deadline is the end of the whole --timeout budget. The agent session and
// the console event helper are both held to it, so neither stage can take
// longer than the user allowed the stop.
func requestVMMStop(s *store.Store, state *store.InstanceState, deadline time.Time) error {
	sock := s.InstanceAgentSocket(state.ID)
	err := signalGuestInitAt(sock, guestSIGTERM, min(guestSignalTimeout, time.Until(deadline)))
	if err == nil {
		return nil
	}
	log.Warnf("instance %s: could not stop the guest through its agent: %v", state.ID, err)
	return requestConsoleStop(state, "the guest agent could not be asked to stop the guest", deadline)
}

// secondVMMStop is stage 2 for a guest that took the SIGTERM and did not
// power off within its half of the budget.
var secondVMMStop = func(state *store.InstanceState, deadline time.Time) error {
	return requestConsoleStop(state, "the guest did not power off after SIGTERM", deadline)
}
