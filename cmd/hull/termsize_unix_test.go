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

//go:build darwin || linux

package main

import (
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestTerminalFdFromSkipsNonTerminals(t *testing.T) {
	_, slave := newPTY(t)
	pipe := newPipe(t)

	fd, ok := terminalFdFrom(int(pipe.Fd()), int(slave.Fd()))
	if !ok {
		t.Fatal("terminalFdFrom found no terminal, want the pty")
	}
	if fd != int(slave.Fd()) {
		t.Errorf("terminalFdFrom = %d, want the pty fd %d", fd, slave.Fd())
	}
}

func TestTerminalFdFromPrefersTheEarlierTerminal(t *testing.T) {
	_, first := newPTY(t)
	_, second := newPTY(t)

	fd, ok := terminalFdFrom(int(first.Fd()), int(second.Fd()))
	if !ok || fd != int(first.Fd()) {
		t.Errorf("terminalFdFrom = %d, %v; want the first pty fd %d, true", fd, ok, first.Fd())
	}
}

// The regression from issue #52: stdin is the terminal and stdout is
// redirected, so the size must come from stdin rather than the 24x80 fallback.
func TestWindowSizeComesFromTerminalWhenStdoutIsRedirected(t *testing.T) {
	master, slave := newPTY(t)
	want := unix.Winsize{Row: 43, Col: 137}
	if err := unix.IoctlSetWinsize(int(master.Fd()), unix.TIOCSWINSZ, &want); err != nil {
		t.Fatalf("set pty window size: %v", err)
	}
	stdout := newPipe(t)

	fd, ok := terminalFdFrom(int(stdout.Fd()), int(slave.Fd()))
	if !ok {
		t.Fatal("terminalFdFrom found no terminal, want the pty on stdin")
	}
	if rows, cols := terminalSize(fd); rows != want.Row || cols != want.Col {
		t.Errorf("terminalSize = %dx%d, want %dx%d", rows, cols, want.Row, want.Col)
	}
}

func TestTerminalSizeFallsBackWithoutATerminal(t *testing.T) {
	pipe := newPipe(t)

	if rows, cols := terminalSize(int(pipe.Fd())); rows != 24 || cols != 80 {
		t.Errorf("terminalSize on a pipe = %dx%d, want the 24x80 fallback", rows, cols)
	}
}

// A resize caught before follow is called reaches resize once it is, with
// the size the terminal has then.
func TestCatchWindowSizeKeepsAnEarlyResize(t *testing.T) {
	master, slave := newPTY(t)
	follow, stop := catchWindowSize(int(slave.Fd()))
	defer stop()
	want := unix.Winsize{Row: 43, Col: 137}
	err := unix.IoctlSetWinsize(int(master.Fd()), unix.TIOCSWINSZ, &want)
	if err != nil {
		t.Fatalf("set pty window size: %v", err)
	}
	// The test does not own the terminal, so the kernel sends it no SIGWINCH.
	err = unix.Kill(unix.Getpid(), unix.SIGWINCH)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan unix.Winsize, 1)
	follow(func(rows, cols uint16) { got <- unix.Winsize{Row: rows, Col: cols} })
	select {
	case ws := <-got:
		if ws != want {
			t.Errorf("resize got %dx%d, want %dx%d", ws.Row, ws.Col, want.Row, want.Col)
		}
	case <-time.After(5 * time.Second):
		t.Error("resize was not called")
	}
}

// stop ends the goroutine follow starts, which would otherwise wait for a
// SIGWINCH for good.
func TestCatchWindowSizeStopEndsFollowing(t *testing.T) {
	_, slave := newPTY(t)
	follow, stop := catchWindowSize(int(slave.Fd()))
	follow(func(rows, cols uint16) {})
	stop()
	waitForGoroutinesOf(t, catchWindowSize)
}
