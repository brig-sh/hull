// Copyright (c) 2026, NOFire AI
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"testing"
	"time"

	"github.com/NOFireAI/urunit/go/termfilter"
)

// These cases pin the escape filter's behaviour on attacks and on output real
// TUIs print. The filter lives in urunit's termfilter package; hull keeps the
// cases because they are what a urunit pin bump has to pass.

// filterGuestOutput runs in through the stream filter that guestTerminalWriter
// uses, as one write, and returns what reaches the terminal.
func filterGuestOutput(t *testing.T, in []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	if _, err := termfilter.NewWriter(&out).Write(in); err != nil {
		t.Fatalf("filter write: %v", err)
	}
	return out.Bytes()
}

// A real terminal treats ESC as an "anywhere" transition: it abandons a CSI
// and starts a new sequence. A scanner that took ESC as the CSI's final byte
// passed "ESC [ ESC ] 52;c;? BEL" as a harmless CSI plus text, and the
// clipboard query reached the terminal.
func TestEscapeCannotBeSmuggledBehindAnAbortedSequence(t *testing.T) {
	const payload = "52;c;?"
	for _, tc := range []struct{ name, in string }{
		{"aborted CSI then OSC 52 query", "\x1b[\x1b]" + payload + "\x07"},
		{"aborted CSI with params", "\x1b[1;2\x1b]" + payload + "\x07"},
		{"aborted charset select then OSC 52", "\x1b(\x1b]" + payload + "\x07"},
		{"aborted CSI then a title report", "\x1b[\x1b[21t"},
		{"aborted CSI then a cursor report", "\x1b[\x1b[6n"},
		{"8-bit CSI aborted then OSC 52", "\x9b\x1b]" + payload + "\x07"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := filterGuestOutput(t, []byte(tc.in))
			if bytes.Contains(out, []byte(payload)) {
				t.Errorf("a clipboard payload reached the terminal: %q", out)
			}
			// The terminal injects the replies to these into the guest's input.
			for _, bad := range []string{"\x1b[21t", "\x1b[6n"} {
				if bytes.Contains(out, []byte(bad)) {
					t.Errorf("a terminal query reached the terminal: %q", out)
				}
			}
		})
	}
}

// A filter that dropped everything would pass the cases above.
func TestOrdinaryOutputStillGetsThrough(t *testing.T) {
	in := "hello \x1b[1mbold\x1b[0m world\r\n"
	if out := filterGuestOutput(t, []byte(in)); string(out) != in {
		t.Errorf("ordinary output was mangled:\n got %q\nwant %q", out, in)
	}
}

// Terminals parse the OSC code as a number, so a leading zero is the same
// sequence to them.
func TestOSCCodesAreComparedNumerically(t *testing.T) {
	for _, in := range []string{
		"\x1b]52;c;?\x07",
		"\x1b]052;c;?\x07",
		"\x1b]0052;c;?\x07",
		"\x1b]1337;Clipboard=x\x07",
		"\x1b]01337;Clipboard=x\x07",
	} {
		if out := filterGuestOutput(t, []byte(in)); len(out) != 0 {
			t.Errorf("%q survived the filter as %q", in, out)
		}
	}
}

// Rebuilding the remaining buffer per C1 introducer made a 1 MiB frame cost
// about 17 s of CPU, enough to wedge `hull exec` and `hull logs`.
func TestC1ScanIsNotQuadratic(t *testing.T) {
	if testing.Short() {
		t.Skip("timing test")
	}
	const n = 1 << 20
	start := time.Now()
	filterGuestOutput(t, bytes.Repeat([]byte{0x9b}, n))
	elapsed := time.Since(start)
	t.Logf("1 MiB of 0x9b filtered in %s", elapsed)
	if elapsed > 2*time.Second {
		t.Errorf("filtering 1 MiB of C1 introducers took %s", elapsed)
	}
}

// If "ESC [ 1;2" reaches the terminal, the next ordinary byte supplies its
// final byte: "hello" turns it into ESC[1;2h, a mode set the guest chose.
func TestNoEscapeFragmentReachesTheTerminal(t *testing.T) {
	for _, tc := range []struct{ name, in string }{
		{"aborted CSI with params, then text", "\x1b[1;2\x1b]52;c;?\x07hello"},
		{"aborted charset select, then text", "\x1b(\x1b]52;c;?\x07hello"},
		{"bare aborted CSI, then text", "\x1b[\x1bhello"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := filterGuestOutput(t, []byte(tc.in))
			if i := bytes.Index(out, []byte("\x1b[")); i >= 0 {
				tail := out[i+2:]
				if len(tail) == 0 || tail[len(tail)-1] < 0x40 || tail[len(tail)-1] > 0x7e {
					t.Errorf("an unterminated CSI reached the terminal: %q", out)
				}
			}
			if !bytes.Contains(out, []byte("hello")) {
				t.Errorf("the ordinary text was dropped along with it: %q", out)
			}
		})
	}
}

// ESC followed by an 8-bit C1 introducer is the same smuggling attack as
// "ESC [ ESC ]": the terminal takes the C1 as a transition into CSI or OSC.
func TestEscapeThenC1IntroducerIsRefused(t *testing.T) {
	const payload = "52;c;aGVsbG8="
	for _, tc := range []struct{ name, in string }{
		{"ESC + OSC introducer, clipboard write", "\x1b\x9d" + payload + "\a"},
		{"ESC + OSC introducer, clipboard read", "\x1b\x9d52;c;?\a"},
		{"ESC + CSI introducer, cursor report", "\x1b\x9b6n"},
		{"ESC + CSI introducer, device attributes", "\x1b\x9bc"},
		{"ESC + DCS introducer", "\x1b\x90whatever\x1b\\"},
		{"leave UTF-8 then smuggle", "\x1b%@\x1b\x9d" + payload + "\a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := filterGuestOutput(t, []byte(tc.in))
			// Without its introducer the rest is literal text on the screen.
			for i, b := range out {
				if b >= 0x80 && b <= 0x9f {
					t.Errorf("an 8-bit C1 introducer survived at %d: %q", i, out)
					break
				}
			}
			if bytes.Contains(out, []byte("\x1b%")) {
				t.Errorf("a charset switch out of UTF-8 survived: %q", out)
			}
			if bytes.Contains(out, []byte("\x1b]")) || bytes.Contains(out, []byte("\x1b[")) {
				t.Errorf("a 7-bit introducer survived: %q", out)
			}
		})
	}
}

// ESC ( 0 is ncurses' smacs, the box-drawing charset. Its final byte, '0', is
// outside the CSI final-byte range, which applied to this family once turned
// every TUI border into the letters lqqqk.
func TestCharsetDesignatorsStillReachTheTerminal(t *testing.T) {
	for _, in := range []string{
		"\x1b(0", "\x1b)0", "\x1b(1", "\x1b(2", "\x1b(B", "\x1b(<", "\x1b(>",
		"\x1b#8", "\x1b#3", "\x1b#4", "\x1b#5", "\x1b#6",
	} {
		if out := filterGuestOutput(t, []byte(in)); string(out) != in {
			t.Errorf("%q was dropped, held or altered, got %q", in, out)
		}
	}
}

// The whole line a TUI emits.
func TestABoxDrawingLineSurvivesIntact(t *testing.T) {
	in := "\x1b(0lqqqk\x1b(B title\r\n"
	if out := filterGuestOutput(t, []byte(in)); string(out) != in {
		t.Errorf("a box-drawing line was mangled:\n got %q\nwant %q", out, in)
	}
}

// The CSI family keeps its stricter final-byte rule.
func TestCSIStillRequiresAProperFinalByte(t *testing.T) {
	for _, in := range []string{"\x1b[1;2\x1b", "\x1b[\x1b", "\x1b[1;2"} {
		if out := filterGuestOutput(t, []byte(in)); bytes.Contains(out, []byte("\x1b[")) {
			t.Errorf("an unterminated CSI reached the terminal: %q", out)
		}
	}
}

// A clipboard SET replaces the host clipboard, so the operator's next paste
// may be a command line the guest chose; bracketed paste keeps a pasted
// newline from running it, so it still takes an Enter. Blocking the set broke
// copy in every TUI, so it passes. A QUERY makes the terminal reply with the
// clipboard's contents into the guest's stdin, and is dropped.
func TestOSC52SetIsAllowedAndQueryIsNot(t *testing.T) {
	for _, tc := range []struct{ name, in string }{
		{"set clipboard, bel-terminated", "\x1b]52;c;aGVsbG8=\x07"},
		{"set clipboard, st-terminated", "\x1b]52;c;aGVsbG8=\x1b\\"},
		{"set primary selection", "\x1b]52;p;aGVsbG8=\x07"},
		{"set several targets", "\x1b]52;cp;aGVsbG8=\x07"},
		{"set with an empty selector", "\x1b]52;;aGVsbG8=\x07"},
		{"clear the clipboard", "\x1b]52;c;!\x07"},
	} {
		t.Run("allowed/"+tc.name, func(t *testing.T) {
			if out := filterGuestOutput(t, []byte(tc.in)); string(out) != tc.in {
				t.Errorf("a clipboard SET was dropped: %q -> %q", tc.in, out)
			}
		})
	}
	for _, tc := range []struct{ name, in string }{
		{"query clipboard", "\x1b]52;c;?\x07"},
		{"query, st-terminated", "\x1b]52;c;?\x1b\\"},
		{"query primary", "\x1b]52;p;?\x07"},
		{"query with padding", "\x1b]52;c; ? \x07"},
		{"query with a leading zero code", "\x1b]052;c;?\x07"},
		{"no data field at all", "\x1b]52;c\x07"},
		{"nothing but the code", "\x1b]52\x07"},
	} {
		t.Run("refused/"+tc.name, func(t *testing.T) {
			if out := filterGuestOutput(t, []byte(tc.in)); len(out) != 0 {
				t.Errorf("a clipboard QUERY reached the terminal: %q -> %q", tc.in, out)
			}
		})
	}
}

// A query must not get through behind something else.
func TestOSC52QueryCannotBeSmuggled(t *testing.T) {
	for _, in := range []string{
		"\x1b[\x1b]52;c;?\x07",                // behind an aborted CSI
		"\x1b\x9d52;c;?\x07",                  // behind an 8-bit introducer
		"\x1bPtmux;\x1b\x1b]52;c;?\x07\x1b\\", // through a tmux passthrough
		"\x1b]52;c;aGk=\x07\x1b]52;c;?\x07",   // a set first, then a query
	} {
		if out := filterGuestOutput(t, []byte(in)); containsClipboardQuery(out) {
			t.Errorf("a clipboard query survived: %q -> %q", in, out)
		}
	}
}

// containsClipboardQuery reports whether b holds an intact OSC 52 whose data
// field is "?".
func containsClipboardQuery(b []byte) bool {
	s := string(b)
	for i := 0; i+2 < len(s); i++ {
		if s[i] != 0x1b || s[i+1] != ']' {
			continue
		}
		rest := s[i+2:]
		end := len(rest)
		for j := 0; j < len(rest); j++ {
			if rest[j] == 0x07 || rest[j] == 0x1b {
				end = j
				break
			}
		}
		body := rest[:end]
		if len(body) > 2 && body[0] == '5' && body[1] == '2' && body[len(body)-1] == '?' {
			return true
		}
	}
	return false
}
