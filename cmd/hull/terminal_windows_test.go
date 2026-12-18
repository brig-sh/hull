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
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// The console tests need the process to have a console. A test run from
// ssh with no pty, from a service or from CI with redirected handles has
// none, and the tests say so and skip.

// openConsole opens the console input and output of this process directly,
// whatever the standard handles are redirected to.
func openConsole(t *testing.T) (in, out windows.Handle) {
	t.Helper()
	open := func(name string) (windows.Handle, error) {
		p, err := windows.UTF16PtrFromString(name)
		if err != nil {
			return 0, err
		}
		return windows.CreateFile(p, windows.GENERIC_READ|windows.GENERIC_WRITE,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
	}
	in, err := open("CONIN$")
	if err != nil {
		t.Skipf("this process has no console (CONIN$: %v); run it through ssh -tt or in a console window", err)
	}
	out, err = open("CONOUT$")
	if err != nil {
		_ = windows.CloseHandle(in)
		t.Skipf("this process has no console (CONOUT$: %v)", err)
	}
	t.Cleanup(func() {
		_ = windows.CloseHandle(in)
		_ = windows.CloseHandle(out)
	})
	return in, out
}

func readModes(t *testing.T, in, out windows.Handle) (inMode, outMode uint32) {
	t.Helper()
	if err := windows.GetConsoleMode(in, &inMode); err != nil {
		t.Fatal(err)
	}
	if err := windows.GetConsoleMode(out, &outMode); err != nil {
		t.Fatal(err)
	}
	return inMode, outMode
}

func TestMakeRawConsoleSetsAndRestoresModes(t *testing.T) {
	in, out := openConsole(t)
	inBefore, outBefore := readModes(t, in, out)
	// Start from the cooked state exec finds on an ordinary console, whatever
	// state the session was left in.
	cooked := inBefore | windows.ENABLE_LINE_INPUT | windows.ENABLE_ECHO_INPUT | windows.ENABLE_PROCESSED_INPUT
	if err := windows.SetConsoleMode(in, cooked); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = windows.SetConsoleMode(in, inBefore) })

	st, err := makeRawConsole(in, out)
	if err != nil {
		t.Fatal(err)
	}
	inRaw, outRaw := readModes(t, in, out)
	for _, bit := range []struct {
		name string
		bit  uint32
	}{
		{"ENABLE_LINE_INPUT", windows.ENABLE_LINE_INPUT},
		{"ENABLE_ECHO_INPUT", windows.ENABLE_ECHO_INPUT},
		{"ENABLE_PROCESSED_INPUT", windows.ENABLE_PROCESSED_INPUT},
	} {
		if inRaw&bit.bit != 0 {
			t.Errorf("%s is still set in raw mode (%#x)", bit.name, inRaw)
		}
	}
	if inRaw&windows.ENABLE_VIRTUAL_TERMINAL_INPUT == 0 {
		t.Errorf("virtual terminal input is not set in raw mode (%#x)", inRaw)
	}
	if outRaw&windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING == 0 {
		t.Errorf("virtual terminal processing is not set on output (%#x)", outRaw)
	}

	restoreTerminal(st)
	inAfter, outAfter := readModes(t, in, out)
	if inAfter != cooked || outAfter != outBefore {
		t.Fatalf("modes after restore in=%#x out=%#x, before in=%#x out=%#x", inAfter, outAfter, cooked, outBefore)
	}

	// A second restore, as exec's defer makes after an explicit one, must
	// not undo what somebody set since.
	other := cooked &^ windows.ENABLE_ECHO_INPUT
	if err := windows.SetConsoleMode(in, other); err != nil {
		t.Fatal(err)
	}
	restoreTerminal(st)
	if got, _ := readModes(t, in, out); got != other {
		t.Errorf("a second restoreTerminal changed the mode from %#x to %#x", other, got)
	}
	restoreTerminal(nil)
}

func TestMakeRawConsoleRefusesANonConsole(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(); _ = w.Close() }()
	if isTerminal(int(r.Fd())) {
		t.Fatal("a pipe is taken for a console")
	}
	if _, err := makeRawConsole(windows.Handle(r.Fd()), windows.Handle(w.Fd())); err == nil {
		t.Fatal("raw mode on a pipe did not fail")
	}
}

func TestTerminalSizeIsTheWindow(t *testing.T) {
	_, out := openConsole(t)
	var info windows.ConsoleScreenBufferInfo
	if err := windows.GetConsoleScreenBufferInfo(out, &info); err != nil {
		t.Fatal(err)
	}
	rows, cols := terminalSize(int(out))
	wantRows := uint16(info.Window.Bottom - info.Window.Top + 1)
	wantCols := uint16(info.Window.Right - info.Window.Left + 1)
	if rows != wantRows || cols != wantCols {
		t.Fatalf("size %dx%d, window is %dx%d", rows, cols, wantRows, wantCols)
	}
	t.Logf("console window: %d rows, %d columns (buffer %d x %d)", rows, cols, info.Size.Y, info.Size.X)
}

// exec -t with stdout redirected sizes the guest from stdin. A console
// input handle has no window, so the console's screen buffer is measured
// for it: the size is the window's, not the 24x80 fallback.
func TestTerminalSizeOfTheConsoleInputIsTheWindow(t *testing.T) {
	in, out := openConsole(t)
	if !isConsoleInput(in) || isConsoleInput(out) {
		t.Fatalf("isConsoleInput: CONIN$ %v, CONOUT$ %v; want true and false", isConsoleInput(in), isConsoleInput(out))
	}
	inRows, inCols := terminalSize(int(in))
	outRows, outCols := terminalSize(int(out))
	if inRows != outRows || inCols != outCols {
		t.Fatalf("size from the input handle %dx%d, from the output handle %dx%d", inRows, inCols, outRows, outCols)
	}
	var info windows.ConsoleScreenBufferInfo
	if err := windows.GetConsoleScreenBufferInfo(in, &info); err == nil {
		t.Fatal("a console input handle has a screen buffer: the test measures nothing")
	}
}

// Ctrl-Break during exec -t restores the console before exec ends, and ends
// it with the code the system's own handler gave it.
func TestTTYInterruptRestoresTheConsoleBeforeExiting(t *testing.T) {
	in, out := openConsole(t)
	inBefore, outBefore := readModes(t, in, out)
	t.Cleanup(func() {
		_ = windows.SetConsoleMode(in, inBefore)
		_ = windows.SetConsoleMode(out, outBefore)
	})
	st, err := makeRawConsole(in, out)
	if err != nil {
		t.Fatal(err)
	}
	sigs := make(chan os.Signal, 1)
	type exited struct {
		code   int
		inMode uint32
	}
	done := make(chan exited, 1)
	go onTTYInterrupt(sigs, st, func(code int) {
		var mode uint32
		_ = windows.GetConsoleMode(in, &mode)
		done <- exited{code, mode}
	})
	sigs <- os.Interrupt
	select {
	case e := <-done:
		if e.code != ttyInterruptExit {
			t.Errorf("exit code %#x, want %#x", e.code, ttyInterruptExit)
		}
		if e.inMode != inBefore {
			t.Errorf("console input mode at exit %#x, want the mode before raw %#x", e.inMode, inBefore)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the interrupt did not end the session")
	}
	// exec's own restore after the handler's changes nothing.
	restoreTerminal(st)
}

// The handler and exec's own exit path may restore at once.
func TestRestoreTerminalFromTwoGoroutines(t *testing.T) {
	st := &termState{in: windows.InvalidHandle, out: windows.InvalidHandle}
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			restoreTerminal(st)
		}()
	}
	wg.Wait()
	if !st.restored {
		t.Fatal("the state was not marked restored")
	}
}

func TestTerminalSizeOfANonConsoleIsTheDefault(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(); _ = w.Close() }()
	rows, cols := terminalSize(int(r.Fd()))
	if rows != fallbackRows || cols != fallbackCols {
		t.Fatalf("size %dx%d for a pipe", rows, cols)
	}
}

func TestWatchSizeFollowsChangesAndStops(t *testing.T) {
	var rows, cols atomic.Uint32
	rows.Store(30)
	cols.Store(100)
	measure := func() (uint16, uint16) { return uint16(rows.Load()), uint16(cols.Load()) }
	follow, stop := watchSize(measure, 5*time.Millisecond)
	defer stop()

	// A change made before follow is called is not lost.
	rows.Store(40)
	time.Sleep(50 * time.Millisecond)
	got := make(chan [2]uint16, 8)
	follow(func(r, c uint16) { got <- [2]uint16{r, c} })
	select {
	case s := <-got:
		if s != [2]uint16{40, 100} {
			t.Fatalf("first size %v, want 40x100", s)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a resize made before follow was lost")
	}

	cols.Store(120)
	select {
	case s := <-got:
		if s != [2]uint16{40, 120} {
			t.Fatalf("second size %v, want 40x120", s)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a resize after follow was not reported")
	}

	stop()
	time.Sleep(50 * time.Millisecond)
	for len(got) > 0 {
		<-got
	}
	rows.Store(50)
	time.Sleep(100 * time.Millisecond)
	if len(got) != 0 {
		t.Fatal("a resize was reported after stop")
	}
}
