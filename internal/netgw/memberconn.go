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
	"sync/atomic"
	"syscall"
	"time"
)

// memberQueueFrames is how many frames wait for a member that is slow to
// read. A member that falls further behind loses the frames that do not fit,
// as a full NIC queue would. Write drops a frame longer than the MTU plus
// memberFrameOverhead, so a member holds at most 256 frames of that size:
// 256 x 1522 bytes, about 381 KiB, at the gateway's MTU of 1500.
const memberQueueFrames = 256

// memberFrameOverhead is what a write to a member carries beyond the MTU: the
// 14-byte Ethernet header, a 4-byte 802.1Q tag a guest may add, and the
// longest length prefix a stream protocol puts in front, QEMU's 4 bytes.
const memberFrameOverhead = 14 + 4 + 4

// memberRetryWait is how long the writer waits before it writes again into a
// socket that answered ENOBUFS.
const memberRetryWait = time.Millisecond

// memberConn is a member's connection as the switch sees it. A write queues
// the frame and returns at once; a goroutine of its own writes the queue to
// the connection.
//
// The switch of gvisor-tap-vsock v0.8.9 writes to a member while it holds
// its write and connection locks. Two things follow from that, and this type
// answers both:
//
//   - A member that stops reading fills its socket, and the next write to it
//     blocks with the locks held. Every other member's traffic stops behind
//     it, and no member can join. Here the switch only fills a bounded queue,
//     and drops the frame when the queue is full. The member loses its own
//     frames and the others go on.
//   - When a write fails, the switch disconnects the member from its send
//     path, while the member's reader can still hold a frame it read before.
//     Handling that frame puts the member's MAC back in the switch with no
//     connection behind it, and the next frame to that MAC dereferences nil,
//     which takes the gateway down. Here the switch never sees a failed
//     write. The writer closes the connection instead, which ends the
//     member's reader, and Accept disconnects the member after its last
//     frame.
//
// The switch hands over one whole frame per write, with its length prefix on
// a stream protocol, so dropping a frame keeps the stream's framing.
type memberConn struct {
	net.Conn
	queue     chan []byte
	maxFrame  int
	cut       *atomic.Bool // nil is never cut.
	done      chan struct{}
	closeOnce sync.Once
	dropped   atomic.Uint64
}

// newMemberConn wraps conn for the switch. A write longer than maxFrame bytes
// is dropped; a maxFrame of 0 drops none. Every frame is dropped while cut is
// set.
func newMemberConn(conn net.Conn, maxFrame int, cut *atomic.Bool) *memberConn {
	c := &memberConn{
		Conn:     conn,
		queue:    make(chan []byte, memberQueueFrames),
		maxFrame: maxFrame,
		cut:      cut,
		done:     make(chan struct{}),
	}
	go c.writeQueue()
	return c
}

// Write queues a copy of b, because the switch reuses its buffer once Write
// returns. It never blocks and never fails.
//
// A frame longer than maxFrame is dropped, as a NIC drops one over its MTU.
// The switch takes a frame of whatever length its sender's prefix gives, and
// a frame queued for every member is a copy held for each of them.
func (c *memberConn) Write(b []byte) (int, error) {
	select {
	case <-c.done:
		return len(b), nil
	default:
	}
	if c.isCut() {
		c.dropped.Add(1)
		return len(b), nil
	}
	if c.maxFrame > 0 && len(b) > c.maxFrame {
		c.dropped.Add(1)
		return len(b), nil
	}
	frame := append([]byte(nil), b...)
	select {
	case c.queue <- frame:
	default:
		c.dropped.Add(1)
	}
	return len(b), nil
}

func (c *memberConn) isCut() bool { return c.cut != nil && c.cut.Load() }

// Close stops the writer and closes the connection. A write blocked on a
// member that stopped reading returns with it.
func (c *memberConn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		close(c.done)
		err = c.Conn.Close()
	})
	return err
}

// writeQueue writes the queued frames in order until the member is closed.
// ENOBUFS means the socket is full for now, so the rest of the frame is
// written again: a write can take part of a frame before it fails, and
// writing those bytes twice repeats a stream protocol's length prefix and
// breaks its framing. Any other error means the connection is gone.
//
// A frame queued before a cut is dropped here, unless part of it is written
// already: the rest follows, to keep the framing.
func (c *memberConn) writeQueue() {
	for {
		select {
		case <-c.done:
			return
		case frame := <-c.queue:
			whole := len(frame)
			for {
				if len(frame) == whole && c.isCut() {
					c.dropped.Add(1)
					break
				}
				n, err := c.Conn.Write(frame)
				if n > 0 && n <= len(frame) {
					frame = frame[n:]
				}
				if err == nil {
					break
				}
				if !errors.Is(err, syscall.ENOBUFS) {
					_ = c.Close()
					return
				}
				select {
				case <-c.done:
					return
				case <-time.After(memberRetryWait):
				}
			}
		}
	}
}
