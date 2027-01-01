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
	"os"
	"os/signal"
	"syscall"
	"time"
)

// signalBound is how long a caught signal may wait to be sent to the guest.
const signalBound = 2 * time.Second

// relaySignals passes the signals caught on sigs to the guest with send, one
// at a time and in order. A signal that cannot get there ends hull instead,
// with end, as it would had hull not caught it:
//   - send has not returned without an error within bound. It blocks when the
//     guest has stopped reading, for one because the command does not read
//     its stdin.
//   - the same signal comes again while the first is still unsent.
//   - guestStopped says that the guest does not run. A send can succeed then,
//     into the buffer of the socket, and nobody reads it.
//
// A signal that was sent is the command's to act on. The agent does not say
// what became of it, so hull waits for the command from then on.
func relaySignals(sigs <-chan os.Signal, bound time.Duration, send func(syscall.Signal) error,
	guestStopped func() bool, end func(syscall.Signal)) {
	// Room for one unsent signal of each kind caught, so neither blocks.
	queue, sent := make(chan syscall.Signal, 8), make(chan syscall.Signal, 8)
	go func() {
		for sig := range queue {
			if send(sig) == nil {
				sent <- sig
			}
		}
	}()
	unsent := map[syscall.Signal]*time.Timer{}
	for {
		select {
		case s := <-sigs:
			sig, ok := s.(syscall.Signal)
			if !ok {
				continue
			}
			if unsent[sig] != nil {
				end(sig)
				return
			}
			unsent[sig] = time.AfterFunc(bound, func() { end(sig) })
			queue <- sig
			if guestStopped() {
				end(sig)
				return
			}
		case sig := <-sent:
			unsent[sig].Stop()
			delete(unsent, sig)
		}
	}
}

// dieBySignal ends hull by sig, so that its parent sees that. The caller has
// restored the terminal.
func dieBySignal(sig syscall.Signal) {
	signal.Reset(sig)
	_ = syscall.Kill(os.Getpid(), sig)
	// The signal can take a moment to arrive. This is for one that does not.
	time.Sleep(time.Second)
	os.Exit(128 + int(sig))
}
