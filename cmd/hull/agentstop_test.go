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
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NOFireAI/urunit/go/agentproto"
)

func TestSignalGuestInit(t *testing.T) {
	serve := func(t *testing.T, reply func(net.Conn)) (string, *session) {
		sock := filepath.Join(shortDir(t), "a.sock")
		sess := &session{}
		serveFakeAgent(t, sock, func(c net.Conn) {
			// The signal session sends no stdin and no close: answer
			// once the open request is in.
			f, err := agentproto.ReadFrame(c)
			if err != nil || f.Type != agentproto.TypeOpen {
				return
			}
			sess.mu.Lock()
			_ = json.Unmarshal(f.Payload, &sess.open)
			sess.opened = true
			sess.mu.Unlock()
			reply(c)
		})
		return sock, sess
	}
	exit := func(code int) func(net.Conn) {
		return func(c net.Conn) {
			_ = agentproto.WriteJSON(c, agentproto.TypeExit, 1, agentproto.Exit{Code: code})
		}
	}

	t.Run("exit 0 is accepted with the exact argv and env", func(t *testing.T) {
		sock, sess := serve(t, exit(0))
		if err := signalGuestInitAt(sock, 15, 5*time.Second); err != nil {
			t.Fatal(err)
		}
		sess.mu.Lock()
		defer sess.mu.Unlock()
		if got := strings.Join(sess.open.Argv, " "); got != "/run/urunc/urunit 15" {
			t.Errorf("argv %q", got)
		}
		if len(sess.open.Env) != 1 || sess.open.Env[0] != "URUNIT_MODE=signal" {
			t.Errorf("env %q", sess.open.Env)
		}
		if sess.open.TTY || sess.open.User != "" {
			t.Errorf("the session asked for more than the signal: %+v", sess.open)
		}
	})
	t.Run("a non-zero exit falls through", func(t *testing.T) {
		sock, _ := serve(t, exit(3))
		err := signalGuestInitAt(sock, 15, 5*time.Second)
		if err == nil || !strings.Contains(err.Error(), "exited with 3") {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("an agent error falls through", func(t *testing.T) {
		sock, _ := serve(t, func(c net.Conn) {
			_ = agentproto.WriteJSON(c, agentproto.TypeError, 1, agentproto.Error{Message: "no such binary"})
		})
		err := signalGuestInitAt(sock, 15, 5*time.Second)
		if err == nil || !strings.Contains(err.Error(), "no such binary") {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("silence falls through after the timeout", func(t *testing.T) {
		release := make(chan struct{})
		sock, _ := serve(t, func(net.Conn) { <-release })
		t.Cleanup(func() { close(release) })
		start := time.Now()
		err := signalGuestInitAt(sock, 15, 300*time.Millisecond)
		if err == nil || !strings.Contains(err.Error(), "no answer") {
			t.Fatalf("got %v", err)
		}
		if time.Since(start) > 5*time.Second {
			t.Errorf("took %v for a 300ms timeout", time.Since(start))
		}
	})
	t.Run("a hang-up before the exit falls through", func(t *testing.T) {
		sock, _ := serve(t, func(net.Conn) {})
		if err := signalGuestInitAt(sock, 15, 5*time.Second); err == nil {
			t.Fatal("a session that ended with no exit counted as sent")
		}
	})
	t.Run("a spent budget does not dial", func(t *testing.T) {
		// The timeout is the stop's remaining budget: with none left the
		// agent is not dialled at all.
		sock := filepath.Join(shortDir(t), "a.sock")
		dialled := make(chan struct{}, 1)
		serveFakeAgent(t, sock, func(net.Conn) { dialled <- struct{}{} })
		err := signalGuestInitAt(sock, 15, 0)
		if err == nil || !strings.Contains(err.Error(), "no time left") {
			t.Fatalf("got %v", err)
		}
		select {
		case <-dialled:
			t.Fatal("the agent was dialled with no time left")
		case <-time.After(200 * time.Millisecond):
		}
	})
	t.Run("an absent socket falls through", func(t *testing.T) {
		err := signalGuestInitAt(filepath.Join(shortDir(t), "none.sock"), 15, time.Second)
		if err == nil || !strings.Contains(err.Error(), "cannot reach the guest agent") {
			t.Fatalf("got %v", err)
		}
	})
}
