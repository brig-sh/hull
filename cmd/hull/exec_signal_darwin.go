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
	"sync/atomic"
	"syscall"
	"time"
)

const (
	// signalBound is how long a caught signal may wait to be sent to the guest.
	signalBound = 2 * time.Second
	// repeatGrace is how long it may still wait once the same signal came
	// again. A write to a guest that reads takes far less, and a user who
	// presses ^C twice does not notice it.
	repeatGrace = 200 * time.Millisecond
)

// relaySignals passes the signals caught on sigs to the guest with send, one
// at a time and in order. A signal that cannot get there ends hull instead,
// with end, as it would had hull not caught it:
//   - send has not returned without an error within bound. It blocks when the
//     guest has stopped reading, for one because the command does not read
//     its stdin.
//   - the same signal came again, and the first is still unsent repeatGrace
//     later. A repeat says that whoever sends it will not wait for the bound.
//     It says nothing against a first signal whose send is about to return,
//     as with two signals a millisecond apart, hence the grace.
//   - guestStopped says that the guest does not run. A send can succeed then,
//     into the buffer of the socket, and nobody reads it.
//
// A repeat is sent like any other signal. Further ones are dropped while it is
// unsent, as the kernel does with a signal that is already pending.
//
// A signal that was sent is the command's to act on. The agent does not say
// what became of it, so hull waits for the command from then on.
func relaySignals(sigs <-chan os.Signal, bound time.Duration, send func(syscall.Signal) error,
	guestStopped func() bool, end func(syscall.Signal)) {
	type caught struct {
		sig    syscall.Signal
		repeat bool // the same signal was unsent when this one came
		sent   atomic.Bool
	}
	// endUnsent ends hull if c is still unsent after d.
	endUnsent := func(c *caught, d time.Duration) {
		time.AfterFunc(d, func() {
			if !c.sent.Load() {
				end(c.sig)
			}
		})
	}
	// Room for the unsent signal of each kind caught and its repeat, so that
	// the loop never blocks.
	queue := make(chan *caught, 8)
	go func() {
		for c := range queue {
			if send(c.sig) == nil {
				c.sent.Store(true)
			}
		}
	}()
	last := map[syscall.Signal]*caught{}
	for s := range sigs {
		sig, ok := s.(syscall.Signal)
		if !ok {
			continue
		}
		prev := last[sig]
		repeat := prev != nil && !prev.sent.Load()
		if repeat {
			endUnsent(prev, repeatGrace)
			if prev.repeat {
				continue
			}
		}
		c := &caught{sig: sig, repeat: repeat}
		last[sig] = c
		endUnsent(c, bound)
		queue <- c
		// Not in the loop: it runs ps, which can take long on a busy host.
		go func() {
			if guestStopped() {
				end(sig)
			}
		}()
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
