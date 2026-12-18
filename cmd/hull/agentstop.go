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

//go:build darwin || windows

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"time"

	"github.com/NOFireAI/urunit/go/agentproto"
)

// The guest signal route is urunc's (cmd/urunc/kill_guest.go at 5c6bc70):
// an agent session that runs the urunit the guest's init staged under
// /run/urunc, with URUNIT_MODE=signal, and that urunit sends its argument
// to the guest's PID 1. It needs nothing from the image.
const (
	guestSignalBinary  = "/run/urunc/urunit"
	guestSignalMode    = "URUNIT_MODE=signal"
	guestSignalTimeout = 5 * time.Second
	guestSignalDial    = 2 * time.Second
	guestSignalStream  = 1
)

// signalGuestInitAt sends sig to the guest's PID 1 through the agent
// socket at sockPath. It returns nil when the guest's urunit exited 0,
// which it does once the signal was sent, and an error for a socket that
// is absent or refuses, an agent that answers with an error, a non-zero
// exit, a lost connection and silence for longer than timeout.
//
// timeout bounds the whole session, the dial included, because it is a
// share of the budget `hull stop --timeout` was given: a dial and a wait
// that each took their own fixed time made a short --timeout a long stop.
func signalGuestInitAt(sockPath string, sig int, timeout time.Duration) error {
	if timeout <= 0 {
		return fmt.Errorf("no time left to reach the guest agent at %s", sockPath)
	}
	end := time.Now().Add(timeout)
	conn, err := net.DialTimeout("unix", sockPath, min(guestSignalDial, timeout))
	if err != nil {
		return fmt.Errorf("cannot reach the guest agent at %s: %w", sockPath, err)
	}
	defer func() { _ = conn.Close() }()
	// A write that blocks is held to the same end as the wait for the exit.
	_ = conn.SetDeadline(end)
	return signalGuestInit(conn, sig, time.Until(end))
}

// signalGuestInit runs the guest's urunit in its signal role over conn, an
// open agent connection, and waits for it to exit.
func signalGuestInit(conn io.ReadWriteCloser, sig int, timeout time.Duration) error {
	req := agentproto.OpenRequest{
		Argv: []string{guestSignalBinary, strconv.Itoa(sig)},
		Env:  []string{guestSignalMode},
	}
	if err := agentproto.WriteJSON(conn, agentproto.TypeOpen, guestSignalStream, req); err != nil {
		return fmt.Errorf("open the signal session: %w", err)
	}

	done := make(chan error, 1)
	go func() {
		for {
			f, err := agentproto.ReadFrame(conn)
			if err != nil {
				// The connection's deadline is the session's end, so a read
				// that ran into it is the same silence the timer below
				// reports, whichever of the two fires first.
				if errors.Is(err, os.ErrDeadlineExceeded) {
					done <- fmt.Errorf("no answer from the guest within %s", timeout)
					return
				}
				done <- fmt.Errorf("signal session lost before the guest confirmed it: %w", err)
				return
			}
			switch f.Type {
			case agentproto.TypeExit:
				var ex agentproto.Exit
				if err := json.Unmarshal(f.Payload, &ex); err != nil {
					done <- fmt.Errorf("decode the exit of the signal session: %w", err)
					return
				}
				if ex.Code != 0 {
					done <- fmt.Errorf("%s exited with %d", guestSignalBinary, ex.Code)
					return
				}
				done <- nil
				return
			case agentproto.TypeError:
				var e agentproto.Error
				_ = json.Unmarshal(f.Payload, &e)
				done <- fmt.Errorf("the guest agent refused the signal session: %s", sanitizeGuestText(e.Message))
				return
			}
		}
	}()

	select {
	case err := <-done:
		return err
	case <-time.After(timeout):
		// Closing the connection ends the reader goroutine.
		_ = conn.Close()
		return fmt.Errorf("no answer from the guest within %s", timeout)
	}
}
