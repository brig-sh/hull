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
	"io"
	"os"
	"os/signal"
	"syscall"
)

// The guest is Linux, so a signal exec forwards goes by its Linux number
// (guestSIGTERM is in agentstop_windows.go). Go's Windows values for
// os.Interrupt and syscall.SIGTERM happen to be the same two numbers; the
// mapping is spelled out so it does not depend on it.
const guestSIGINT = 2

// forwardExecSignals passes Ctrl-C, Ctrl-Break and SIGTERM to the guest as
// signals 2 and 15 for the rest of the process's life. exec uses it when
// no raw console is turning the keys into bytes.
func forwardExecSignals(send func(sig int)) {
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	go func() {
		for sig := range sigs {
			if sig == syscall.SIGTERM {
				send(guestSIGTERM)
			} else {
				send(guestSIGINT)
			}
		}
	}()
}

// execStdin is what exec reads the user's input from. raw is a session on
// a console exec has made raw (-t with a console on stdin): the console is
// read through ReadConsoleW, so Ctrl-Z reaches the guest as a byte. Every
// other stdin is read as it is, a console in line mode included: there
// Ctrl-Z Enter is the end of input, which Go's read reports and
// ReadConsoleW does not, so a session without -t would never see its
// stdin end.
func execStdin(raw bool) io.Reader {
	if !raw {
		return os.Stdin
	}
	if r := newConsoleReader(os.Stdin); r != nil {
		return r
	}
	return os.Stdin
}

// ttyInterruptExit is the code exec -t ends with on Ctrl-Break: the one
// the system's own handler ended it with before exec caught the event, so
// a script sees the same code.
const ttyInterruptExit = 0xC000013A // STATUS_CONTROL_C_EXIT

// catchTTYInterrupt handles Ctrl-Break and the console being closed during
// an exec -t session. Raw input turns Ctrl-C into a byte for the guest,
// but Ctrl-Break is always an event, and with no handler Go's default ends
// the process at once, leaving the user's console with no echo and no line
// editing. Here the console is restored first and then exec ends, as it
// did before.
func catchTTYInterrupt(t *termState) {
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	go onTTYInterrupt(sigs, t, os.Exit)
}

// onTTYInterrupt waits for the first signal on sigs, restores t and calls
// exit.
func onTTYInterrupt(sigs <-chan os.Signal, t *termState, exit func(code int)) {
	<-sigs
	restoreTerminal(t)
	exit(ttyInterruptExit)
}
