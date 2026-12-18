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
	"fmt"
	"os"
	"sync"

	"golang.org/x/sys/windows"
)

// isTerminal reports whether fd, a handle as os.File.Fd returns it on
// Windows, is a console. GetConsoleMode fails for a pipe, a file or NUL.
func isTerminal(fd int) bool {
	var mode uint32
	return windows.GetConsoleMode(windows.Handle(fd), &mode) == nil
}

// termState is what makeRawTerminal changed, so restoreTerminal can put it
// back: the console input and output handles and the modes they had.
type termState struct {
	in, out       windows.Handle
	inOld, outOld uint32
	outSet        bool
	// mu guards restored: the Ctrl-Break handler restores from its own
	// goroutine while exec may be restoring on its way out.
	mu       sync.Mutex
	restored bool
}

// makeRawTerminal takes over the console behind fd for a guest terminal.
// Line input, echo and processed input are cleared, so every key reaches
// the guest as the bytes it sends and the guest's own line discipline does
// the editing and the echo; Ctrl-C is the byte 0x03 and not an event for
// hull. Virtual terminal input makes the arrow and function keys escape
// sequences, which is what a Linux terminal expects. Stdout gets virtual
// terminal processing, so the guest's escape sequences are drawn.
//
// The returned state is what restoreTerminal needs. Stdout that is not a
// console, a pipe or a file, is left alone.
func makeRawTerminal(fd int) (*termState, error) {
	return makeRawConsole(windows.Handle(fd), windows.Handle(os.Stdout.Fd()))
}

// makeRawConsole is makeRawTerminal for explicit input and output handles.
func makeRawConsole(in, out windows.Handle) (*termState, error) {
	t := &termState{in: in, out: out}
	if err := windows.GetConsoleMode(in, &t.inOld); err != nil {
		return nil, fmt.Errorf("read the console input mode: %w", err)
	}
	raw := (t.inOld &^ (windows.ENABLE_LINE_INPUT | windows.ENABLE_ECHO_INPUT |
		windows.ENABLE_PROCESSED_INPUT)) | windows.ENABLE_VIRTUAL_TERMINAL_INPUT
	if err := windows.SetConsoleMode(in, raw); err != nil {
		return nil, fmt.Errorf("set the console input mode: %w", err)
	}
	if err := windows.GetConsoleMode(out, &t.outOld); err == nil {
		t.outSet = windows.SetConsoleMode(out,
			t.outOld|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING|windows.ENABLE_PROCESSED_OUTPUT) == nil
	}
	return t, nil
}

// restoreTerminal puts back the modes makeRawTerminal found. It does
// nothing for nil, and a second call does nothing: exec restores on its
// own exit paths and again from a defer.
func restoreTerminal(t *termState) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.restored {
		return
	}
	t.restored = true
	_ = windows.SetConsoleMode(t.in, t.inOld)
	if t.outSet {
		_ = windows.SetConsoleMode(t.out, t.outOld)
	}
}
