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
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/NOFireAI/urunit/go/agentproto"
	"golang.org/x/sys/windows"
)

// TestExecTTYRestoresConsoleModes runs hull exec -t in a child that shares
// this process's console, against a fake agent, and compares the console's
// modes before and after for the three ways an exec ends.
func TestExecTTYRestoresConsoleModes(t *testing.T) {
	in, out := openConsole(t)
	inBefore, outBefore := readModes(t, in, out)
	t.Cleanup(func() {
		_ = windows.SetConsoleMode(in, inBefore)
		_ = windows.SetConsoleMode(out, outBefore)
	})
	// Line input on, so a child that fails to restore is seen to.
	cooked := inBefore | windows.ENABLE_LINE_INPUT | windows.ENABLE_ECHO_INPUT | windows.ENABLE_PROCESSED_INPUT
	cooked &^= windows.ENABLE_VIRTUAL_TERMINAL_INPUT
	if err := windows.SetConsoleMode(in, cooked); err != nil {
		t.Fatal(err)
	}
	_, outNow := readModes(t, in, out)

	cases := []struct {
		name     string
		reply    func(net.Conn)
		wantCode int
		wantErr  string
	}{
		{"exit", func(c net.Conn) {
			_ = agentproto.WriteJSON(c, agentproto.TypeExit, 1, agentproto.Exit{Code: 3})
		}, 3, ""},
		{"agent error", func(c net.Conn) {
			_ = agentproto.WriteJSON(c, agentproto.TypeError, 1, agentproto.Error{Message: "refused"})
		}, 1, "guest agent: refused"},
		{"lost connection", func(net.Conn) {}, 1, "connection to guest agent lost"},
	}
	for i, tc := range cases {
		id := "m" + string(rune('a'+i))
		dir, sock := runningInstance(t, id, "running", "0")
		sess := &session{}
		opened := make(chan struct{}, 1)
		serveFakeAgent(t, sock, func(c net.Conn) {
			// A tty session sends no close on its own: answer when the
			// open request has arrived.
			f, err := agentproto.ReadFrame(c)
			if err != nil || f.Type != agentproto.TypeOpen {
				return
			}
			sess.mu.Lock()
			sess.opened = true
			_ = json.Unmarshal(f.Payload, &sess.open)
			sess.mu.Unlock()
			opened <- struct{}{}
			// Let hull take the console over before the session ends, so
			// the restore has something to undo.
			time.Sleep(300 * time.Millisecond)
			tc.reply(c)
		})
		// Handles of their own for the child, so that closing them here
		// does not close the ones the test reads the modes with.
		cin, err := os.OpenFile("CONIN$", os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		cout, err := os.OpenFile("CONOUT$", os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		res := runExecChildWith(t, dir, func(c *exec.Cmd) {
			c.Stdin, c.Stdout = cin, cout
		}, "exec", "-t", id, "--", "sh")
		_ = cin.Close()
		_ = cout.Close()
		if res.code != tc.wantCode {
			t.Errorf("%s: exit %d, want %d; stderr %q", tc.name, res.code, tc.wantCode, res.stderr)
		}
		if tc.wantErr != "" && !strings.Contains(res.stderr, tc.wantErr) {
			t.Errorf("%s: stderr %q lacks %q", tc.name, res.stderr, tc.wantErr)
		}
		select {
		case <-opened:
		default:
			t.Errorf("%s: no open request reached the agent", tc.name)
		}
		sess.mu.Lock()
		if !sess.open.TTY || sess.open.Rows == 0 || sess.open.Cols == 0 {
			t.Errorf("%s: open request %+v lacks a tty and a size", tc.name, sess.open)
		}
		sess.mu.Unlock()
		inAfter, outAfter := readModes(t, in, out)
		if inAfter != cooked || outAfter != outNow {
			t.Errorf("%s: console modes after exec in=%#x out=%#x, before in=%#x out=%#x",
				tc.name, inAfter, outAfter, cooked, outNow)
		}
	}
}
