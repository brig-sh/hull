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

package netgw

import (
	"errors"
	"net"
	"sync"
	"syscall"
)

// memberConn is a member's connection as the switch sees it. A failed write
// closes the connection and reports success, so the frame is dropped.
//
// The switch of gvisor-tap-vsock v0.8.9 disconnects a member from its send
// path when a write to it fails. The member's reader can still hold a frame
// it read before that. Handling the frame puts the member's MAC back in the
// switch's table with no connection behind it, and the next frame sent to
// that MAC dereferences nil. The panic takes the gateway down for every
// member.
//
// With the write error hidden, only Accept disconnects a member. It does so
// once the closed connection has ended the member's reader, so no frame of
// the member is handled after it. ENOBUFS is passed through, because the
// switch retries it until the socket has room.
type memberConn struct {
	net.Conn
	closeOnce sync.Once
}

func (c *memberConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	if err == nil || errors.Is(err, syscall.ENOBUFS) {
		return n, err
	}
	c.closeOnce.Do(func() { _ = c.Conn.Close() })
	return len(b), nil
}
