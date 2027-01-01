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
	"fmt"
	"net"
	"time"

	"github.com/NOFireAI/urunit/go/agentproto"
)

// pingStream is the stream a ping uses. Sessions use stream 1 and up.
const pingStream uint32 = 0

// execHandshakeTimeout bounds the ping `hull exec` sends before it opens a
// session. A running agent answers at once.
const execHandshakeTimeout = 5 * time.Second

// pingAgent checks that the guest agent itself is at the other end of conn.
//
// The agent socket belongs to the VMM, so a dial succeeds before the guest
// agent listens. A ping is an open request with an empty argv. urunit's
// agent answers it at once with an error frame, keeps the connection, and
// starts no process. Any frame counts as the answer. The deadline is cleared when the agent answers, so the caller
// can open a session on the same connection.
func pingAgent(conn net.Conn, timeout time.Duration) error {
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return fmt.Errorf("%w: %v", errAgentTransport, err)
	}
	if err := agentproto.WriteJSON(conn, agentproto.TypeOpen, pingStream, agentproto.OpenRequest{Argv: []string{}}); err != nil {
		return fmt.Errorf("%w: send ping: %v", errAgentTransport, err)
	}
	if _, err := agentproto.ReadFrame(conn); err != nil {
		return fmt.Errorf("%w: no answer to ping: %v", errAgentTransport, err)
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return fmt.Errorf("%w: %v", errAgentTransport, err)
	}
	return nil
}
