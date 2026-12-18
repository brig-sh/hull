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
	"bytes"
	"os"
	"testing"
	"unicode/utf16"
)

func TestUTF16DecoderASCII(t *testing.T) {
	var d utf16Decoder
	got := d.decode(nil, utf16.Encode([]rune("echo typed-ok\r")))
	if string(got) != "echo typed-ok\r" {
		t.Fatalf("got %q", got)
	}
}

func TestUTF16DecoderMultibyte(t *testing.T) {
	var d utf16Decoder
	in := "héllo €"
	if got := d.decode(nil, utf16.Encode([]rune(in))); string(got) != in {
		t.Fatalf("got %q, want %q", got, in)
	}
}

// A console read can end between the halves of a surrogate pair. The high
// half is held and the character comes out whole on the next read.
func TestUTF16DecoderSurrogatePairSplitAcrossReads(t *testing.T) {
	const emoji = "\U0001F600"
	units := utf16.Encode([]rune("a" + emoji + "b"))
	if len(units) != 4 {
		t.Fatalf("test input has %d units", len(units))
	}
	var d utf16Decoder
	first := d.decode(nil, units[:2]) // "a" and the high surrogate
	if string(first) != "a" {
		t.Fatalf("first read gave %q, want only the a", first)
	}
	second := d.decode(nil, units[2:])
	if string(second) != emoji+"b" {
		t.Fatalf("second read gave %q, want the whole character and b", second)
	}
}

func TestUTF16DecoderLoneSurrogates(t *testing.T) {
	var d utf16Decoder
	// A low half alone, a high half followed by an ordinary character.
	got := d.decode(nil, []uint16{0xDC00, 0xD83D, 'x'})
	if string(got) != "��x" {
		t.Fatalf("got %q", got)
	}
}

// Ctrl-Z first in a read is the byte 0x1A and not the end of input.
func TestUTF16DecoderCtrlZIsData(t *testing.T) {
	var d utf16Decoder
	got := d.decode(nil, []uint16{0x1A})
	if !bytes.Equal(got, []byte{0x1A}) {
		t.Fatalf("got % x, want 1a", got)
	}
	got = d.decode(nil, []uint16{0x1A, 'a', 0x04})
	if !bytes.Equal(got, []byte{0x1A, 'a', 0x04}) {
		t.Fatalf("got % x", got)
	}
}

func TestNewConsoleReaderLeavesPipesAlone(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(); _ = w.Close() }()
	if newConsoleReader(r) != nil {
		t.Fatal("a pipe was taken for a console")
	}
	f, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if newConsoleReader(f) != nil {
		t.Fatal("NUL was taken for a console")
	}
}

// exec without -t reads a console stdin as Go reads it, so Ctrl-Z Enter on
// a line-mode console ends its input. Only a raw -t session reads it with
// ReadConsoleW.
func TestExecStdinReadsTheConsoleRawOnlyForATTY(t *testing.T) {
	f, err := os.OpenFile("CONIN$", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("this process has no console: %v", err)
	}
	defer func() { _ = f.Close() }()
	saved := os.Stdin
	os.Stdin = f
	t.Cleanup(func() { os.Stdin = saved })

	if r, ok := execStdin(false).(*os.File); !ok || r != f {
		t.Fatalf("exec without -t reads %T from a console stdin, want the *os.File itself", execStdin(false))
	}
	if _, ok := execStdin(true).(*consoleReader); !ok {
		t.Fatalf("exec -t reads %T from a console stdin, want a *consoleReader", execStdin(true))
	}

	// A stdin that is no console is read as it is either way.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close(); _ = w.Close() }()
	os.Stdin = r
	if got, ok := execStdin(true).(*os.File); !ok || got != r {
		t.Fatalf("exec -t reads %T from a pipe, want the pipe", execStdin(true))
	}
}

func TestConsoleReaderOnTheConsole(t *testing.T) {
	f, err := os.OpenFile("CONIN$", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("this process has no console: %v", err)
	}
	defer func() { _ = f.Close() }()
	if newConsoleReader(f) == nil {
		t.Fatal("the console input was not taken for a console")
	}
}
