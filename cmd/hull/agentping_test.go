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
	"encoding/json"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/NOFireAI/urunit/go/agentproto"
)

// pingFake is a guest agent behind a VMM bridge. Before upAt it accepts and
// closes every connection, like a bridge whose guest is not listening yet.
// When silent is set it accepts, reads and never answers, like a bridge that
// holds the connection. Otherwise it answers as urunit's agent does: an
// empty argv gets an error frame on its stream, any other open gets an exit
// frame. It records every open request it reads.
type pingFake struct {
	upAt   time.Time
	silent bool

	mu    sync.Mutex
	opens []openSeen
}

type openSeen struct {
	stream uint32
	argv   []string
}

func (f *pingFake) seen() []openSeen {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]openSeen(nil), f.opens...)
}

func (f *pingFake) serve(t *testing.T, sockPath string) {
	t.Helper()
	l, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("fake agent listen: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			if time.Now().Before(f.upAt) {
				_ = conn.Close()
				continue
			}
			go f.session(conn)
		}
	}()
}

func (f *pingFake) session(c net.Conn) {
	defer func() { _ = c.Close() }()
	for {
		fr, err := agentproto.ReadFrame(c)
		if err != nil {
			return
		}
		if fr.Type != agentproto.TypeOpen {
			continue
		}
		var req agentproto.OpenRequest
		_ = json.Unmarshal(fr.Payload, &req)
		f.mu.Lock()
		f.opens = append(f.opens, openSeen{stream: fr.Stream, argv: req.Argv})
		f.mu.Unlock()
		if f.silent {
			continue
		}
		if len(req.Argv) == 0 {
			_ = agentproto.WriteJSON(c, agentproto.TypeError, fr.Stream, agentproto.Error{Message: "empty argv"})
			continue
		}
		_ = agentproto.WriteJSON(c, agentproto.TypeExit, fr.Stream, agentproto.Exit{Code: 0})
	}
}

func TestPingAgentStartsNoProcessAndKeepsTheConnection(t *testing.T) {
	s := seedRunning(t, "ping1")
	f := &pingFake{}
	f.serve(t, s.InstanceAgentSocket("ping1"))

	conn, err := net.Dial("unix", s.InstanceAgentSocket("ping1"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := pingAgent(conn, time.Second); err != nil {
		t.Fatalf("ping: %v", err)
	}
	// The session that follows a ping rides the same connection.
	if err := agentproto.WriteJSON(conn, agentproto.TypeOpen, 1, agentproto.OpenRequest{Argv: []string{"/bin/true"}}); err != nil {
		t.Fatal(err)
	}
	fr, err := agentproto.ReadFrame(conn)
	if err != nil || fr.Type != agentproto.TypeExit || fr.Stream != 1 {
		t.Fatalf("session after ping: frame %+v, err %v", fr, err)
	}
	opens := f.seen()
	if len(opens) != 2 || opens[0].stream != pingStream || len(opens[0].argv) != 0 {
		t.Fatalf("want an empty-argv ping on stream %d before the session, got %+v", pingStream, opens)
	}
}

func TestPingAgentTimesOutOnAHoldingBridge(t *testing.T) {
	s := seedRunning(t, "ping2")
	f := &pingFake{silent: true}
	f.serve(t, s.InstanceAgentSocket("ping2"))

	conn, err := net.Dial("unix", s.InstanceAgentSocket("ping2"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	began := time.Now()
	err = pingAgent(conn, 200*time.Millisecond)
	if !errors.Is(err, errAgentTransport) {
		t.Fatalf("ping of a silent bridge: err = %v, want errAgentTransport", err)
	}
	if took := time.Since(began); took > time.Second {
		t.Fatalf("ping overran its 200ms deadline: took %v", took)
	}
}
