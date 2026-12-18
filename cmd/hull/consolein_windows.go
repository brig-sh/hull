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
	"io"
	"os"
	"unicode"
	"unicode/utf16"

	"golang.org/x/sys/windows"
)

// utf16Decoder turns what ReadConsoleW returns into UTF-8. A console
// delivers UTF-16, and one read can end between the two halves of a
// surrogate pair, so the high half is kept for the next read. A half with
// no partner becomes U+FFFD, as it does in Go's own conversions.
type utf16Decoder struct {
	high uint16 // a high surrogate waiting for its low half, or 0
}

// decode appends the UTF-8 of units to dst. Every unit is data: U+001A is
// the byte 0x1A like any other.
func (d *utf16Decoder) decode(dst []byte, units []uint16) []byte {
	for _, u := range units {
		if d.high != 0 {
			h := d.high
			d.high = 0
			if u >= 0xDC00 && u < 0xE000 {
				dst = appendRune(dst, utf16.DecodeRune(rune(h), rune(u)))
				continue
			}
			dst = appendRune(dst, unicode.ReplacementChar)
		}
		switch {
		case u >= 0xD800 && u < 0xDC00:
			d.high = u
		case u >= 0xDC00 && u < 0xE000:
			dst = appendRune(dst, unicode.ReplacementChar)
		default:
			dst = appendRune(dst, rune(u))
		}
	}
	return dst
}

func appendRune(dst []byte, r rune) []byte {
	return append(dst, string(r)...)
}

// consoleReader reads a console's input with ReadConsoleW. Go's own read
// of a console goes through ReadFile, which depends on the input code page,
// and treats a read that starts with 0x1A (Ctrl-Z) as the end of the file.
// A guest terminal wants the byte: `cat` there ends on Ctrl-D, and Ctrl-Z
// is a key like any other.
type consoleReader struct {
	h       windows.Handle
	dec     utf16Decoder
	units   []uint16
	pending []byte // decoded and not yet handed out
}

// newConsoleReader returns a reader for f when f is a console input, and
// nil when it is a pipe, a file or NUL, which are read as they are.
func newConsoleReader(f *os.File) *consoleReader {
	h := windows.Handle(f.Fd())
	var mode uint32
	if windows.GetConsoleMode(h, &mode) != nil {
		return nil
	}
	return &consoleReader{h: h, units: make([]uint16, 1024)}
}

// Read implements io.Reader. A read that returns no characters is the end
// of input, which is what a closed console handle gives.
func (r *consoleReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for len(r.pending) == 0 {
		var n uint32
		if err := windows.ReadConsole(r.h, &r.units[0], uint32(len(r.units)), &n, nil); err != nil {
			return 0, err
		}
		if n == 0 {
			return 0, io.EOF
		}
		r.pending = r.dec.decode(r.pending[:0], r.units[:n])
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}
