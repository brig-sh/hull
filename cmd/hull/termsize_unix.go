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
	"os"
	"os/signal"
	"syscall"
	"unsafe"
)

// terminalSize returns the window size of fd, or 24x80 when unavailable.
func terminalSize(fd int) (rows, cols uint16) {
	var ws struct {
		Row, Col, Xpixel, Ypixel uint16
	}
	_, _, errno := syscall.Syscall6(syscall.SYS_IOCTL, uintptr(fd),
		uintptr(syscall.TIOCGWINSZ), uintptr(unsafe.Pointer(&ws)), 0, 0, 0)
	if errno != 0 || ws.Row == 0 || ws.Col == 0 {
		return fallbackRows, fallbackCols
	}
	return ws.Row, ws.Col
}

// catchWindowSize starts catching SIGWINCH for a session whose terminal size
// is measured from fd. follow re-measures fd on each SIGWINCH caught, those
// caught before follow was called among them, and hands the size to resize.
// stop stops catching SIGWINCH, and ends follow's loop.
//
// Catching and following are apart because a session can have a size to
// follow before it has anywhere to send one: a resize while it is still being
// set up is caught, and reaches it once follow is called.
func catchWindowSize(fd int) (follow func(resize func(rows, cols uint16)), stop func()) {
	winch := make(chan os.Signal, 1)
	signal.Notify(winch, syscall.SIGWINCH)
	follow = func(resize func(rows, cols uint16)) {
		go func() {
			for range winch {
				resize(terminalSize(fd))
			}
		}()
	}
	return follow, func() {
		// Once Stop returns no SIGWINCH is sent on winch, so closing it is
		// safe, and it ends the loop, which would otherwise wait for good.
		signal.Stop(winch)
		close(winch)
	}
}
