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
	"io"
	"os"

	"github.com/NOFireAI/urunit/go/termfilter"
)

// Everything a guest prints lands on the operator's terminal, and some escape
// sequences make a terminal type a reply into its input buffer. urunit's
// termfilter drops those and documents the policy; hull wraps it with its own
// switch. OSC 52 clipboard writes pass so TUIs can copy; clipboard queries
// are dropped so a guest cannot read the host clipboard.

// guestTerminalWriter wraps f in the filter when f is an interactive terminal,
// and returns f unchanged otherwise.
func guestTerminalWriter(f *os.File) io.Writer {
	if terminalFilterDisabled() {
		return f
	}
	return termfilter.Writer(f)
}

// TerminalFilterEnv turns the guest-output filter off.
//
// This exists because the filter broke copy/paste in the field and the only
// remedy was to wait for a new release. A control that can strand somebody with
// no way out is worse than one that can be switched off knowingly: people who
// hit a bug reach for the biggest hammer they have, and if that is "stop using
// hull" the filter has cost more than it saved.
//
// Turning it off gives the guest the operator's terminal: OSC 52 can then read
// the clipboard, DCS passes through tmux to the outer terminal, and a
// cursor-position query types its reply onto the shell's stdin. It is the right
// thing to reach for when the filter is in the way, and the wrong thing to
// leave set.
const TerminalFilterEnv = "HULL_TERMINAL_FILTER"

// terminalFilterDisabled reports whether TerminalFilterEnv turns the filter
// off. Anything unrecognised leaves it ON: a typo must not be the thing that
// silently disables it -- the same reasoning as ParseVerifyMode.
func terminalFilterDisabled() bool {
	return termfilter.Disabled(os.Getenv(TerminalFilterEnv))
}

// sanitizeGuestTextIfEnabled is sanitizeGuestText, honouring the same switch,
// so a person who turns the filter off is not left with half of it running.
func sanitizeGuestTextIfEnabled(sIn string) string {
	if terminalFilterDisabled() {
		return sIn
	}
	return sanitizeGuestText(sIn)
}

// sanitizeGuestText makes a guest-chosen string safe to put in a message hull
// prints itself.
//
// The stream filter only covers what goes through guestTerminalWriter. An
// error carrying the agent's own TypeError.Message reaches the terminal
// through fatal(), a compose healthcheck failure reaches it through a wrapped
// error, and `compose top` printed the guest's ps output with fmt.Printf. All
// of those are guest-controlled bytes on an unfiltered path, which is the same
// clipboard-write primitive with a different carrier.
func sanitizeGuestText(sIn string) string {
	return termfilter.Sanitize(sIn)
}
