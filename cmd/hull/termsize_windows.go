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
	"sync"
	"time"

	"golang.org/x/sys/windows"
)

// resizePollInterval is how often a console's window is measured for a
// change. A Windows console sends hull no SIGWINCH.
const resizePollInterval = 250 * time.Millisecond

// terminalSize returns the size of the window of the console behind fd, in
// rows and columns, or 24x80 when fd is not a console. It is the window
// and not the buffer that is measured: the buffer is usually thousands of
// rows tall.
//
// Only an output handle has a window to measure. windowSize falls back to
// stdin when stdout is redirected, and a console input handle fails
// GetConsoleScreenBufferInfo, which gave every `exec -t ... > file` 24x80.
// For an input handle the console's active screen buffer, CONOUT$, is
// measured instead: it is the window the user is looking at.
func terminalSize(fd int) (rows, cols uint16) {
	h := windows.Handle(fd)
	if isConsoleInput(h) {
		out, err := openConsoleOutput()
		if err != nil {
			return fallbackRows, fallbackCols
		}
		defer func() { _ = windows.CloseHandle(out) }()
		h = out
	}
	return screenSize(h)
}

// isConsoleInput reports whether h is a console input handle: it has a
// console mode and no screen buffer.
func isConsoleInput(h windows.Handle) bool {
	var mode uint32
	if windows.GetConsoleMode(h, &mode) != nil {
		return false
	}
	var info windows.ConsoleScreenBufferInfo
	return windows.GetConsoleScreenBufferInfo(h, &info) != nil
}

// openConsoleOutput opens the active screen buffer of this process's
// console. Reading its size needs GENERIC_READ.
func openConsoleOutput() (windows.Handle, error) {
	name, err := windows.UTF16PtrFromString("CONOUT$")
	if err != nil {
		return 0, err
	}
	return windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
}

// screenSize is terminalSize for a console output handle.
func screenSize(h windows.Handle) (rows, cols uint16) {
	var info windows.ConsoleScreenBufferInfo
	if err := windows.GetConsoleScreenBufferInfo(h, &info); err != nil {
		return fallbackRows, fallbackCols
	}
	r := int(info.Window.Bottom) - int(info.Window.Top) + 1
	c := int(info.Window.Right) - int(info.Window.Left) + 1
	if r <= 0 || c <= 0 {
		return fallbackRows, fallbackCols
	}
	return uint16(r), uint16(c)
}

// catchWindowSize starts watching the window of the console behind fd for
// a session whose terminal size was measured from it. follow hands every
// size that differs from the last one seen to resize, changes made before
// follow was called among them. stop ends the watching.
//
// Catching and following are apart for the reason they are on unix: a
// session can have a size to follow before it has anywhere to send one.
func catchWindowSize(fd int) (follow func(resize func(rows, cols uint16)), stop func()) {
	return watchSize(func() (uint16, uint16) { return terminalSize(fd) }, resizePollInterval)
}

// watchSize is catchWindowSize for any measurement.
func watchSize(measure func() (rows, cols uint16), every time.Duration) (follow func(resize func(rows, cols uint16)), stop func()) {
	type size struct{ rows, cols uint16 }
	var (
		mu      sync.Mutex
		changed = make(chan size, 1)
		done    = make(chan struct{})
		once    sync.Once
	)
	lastRows, lastCols := measure()
	go func() {
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
			}
			r, c := measure()
			mu.Lock()
			if r != lastRows || c != lastCols {
				lastRows, lastCols = r, c
				// Keep only the newest size when follow has not
				// collected the last one yet.
				select {
				case <-changed:
				default:
				}
				changed <- size{r, c}
			}
			mu.Unlock()
		}
	}()
	follow = func(resize func(rows, cols uint16)) {
		go func() {
			for {
				select {
				case <-done:
					return
				case s := <-changed:
					resize(s.rows, s.cols)
				}
			}
		}()
	}
	return follow, func() { once.Do(func() { close(done) }) }
}
