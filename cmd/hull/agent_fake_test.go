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
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/NOFireAI/urunit/go/agentproto"

	"github.com/brig-sh/hull/pkg/store"
)

// A fake guest agent: it listens where hull dials, speaks pkg/agentproto,
// and keeps what the client sent.

// serveFakeAgent serves one connection at a time on sock and hands each to
// handle. It returns when the test ends.
func serveFakeAgent(t *testing.T, sock string, handle func(net.Conn)) {
	t.Helper()
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	t.Cleanup(func() {
		_ = l.Close()
		wg.Wait()
	})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			handle(c)
			_ = c.Close()
		}
	}()
}

// shortDir is a temporary directory with a path short enough for a socket.
func shortDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "hx")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	return d
}

// runningInstance records an instance in a new store and returns the store
// directory and the instance's agent socket.
func runningInstance(t *testing.T, id, status, user string) (dir, sock string) {
	t.Helper()
	dir = shortDir(t)
	markTestStore(t, dir)
	s, err := store.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	bundle := s.InstanceBundleDir(id)
	if err := os.MkdirAll(bundle, 0o700); err != nil {
		t.Fatal(err)
	}
	spec := fmt.Sprintf(`{"process":{"user":{"uid":%s,"gid":%s}}}`, user, user)
	if err := os.WriteFile(filepath.Join(bundle, "config.json"), []byte(spec), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveInstance(&store.InstanceState{
		ID: id, Status: status, StartTime: time.Now(), BundleDir: bundle,
	}); err != nil {
		t.Fatal(err)
	}
	return dir, s.InstanceAgentSocket(id)
}

// session is what a fake agent saw of one client.
type session struct {
	mu      sync.Mutex
	open    agentproto.OpenRequest
	opened  bool
	stdin   bytes.Buffer
	closed  bool
	signals []int
	resizes []agentproto.Resize
}

// serveSession reads frames until the client closes stdin, then answers
// with reply and returns.
func serveSession(c net.Conn, s *session, reply func(net.Conn)) {
	for {
		f, err := agentproto.ReadFrame(c)
		if err != nil {
			return
		}
		s.mu.Lock()
		switch f.Type {
		case agentproto.TypeOpen:
			_ = json.Unmarshal(f.Payload, &s.open)
			s.opened = true
		case agentproto.TypeStdin:
			s.stdin.Write(f.Payload)
		case agentproto.TypeSignal:
			var sg agentproto.Signal
			_ = json.Unmarshal(f.Payload, &sg)
			s.signals = append(s.signals, sg.Signal)
		case agentproto.TypeResize:
			var r agentproto.Resize
			_ = json.Unmarshal(f.Payload, &r)
			s.resizes = append(s.resizes, r)
		case agentproto.TypeCloseStdin:
			s.closed = true
			s.mu.Unlock()
			reply(c)
			return
		}
		s.mu.Unlock()
	}
}
