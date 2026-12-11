// Copyright (c) 2026, NOFire AI
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/NOFireAI/urunit/go/termfilter"
)

// A pipe, a file or a CI log has no input buffer to write into, and rewriting
// captured output would be a bug of its own.
func TestGuestOutputIsNotFilteredWhenStdoutIsNotATerminal(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if w := guestTerminalWriter(f); w != f {
		t.Fatalf("a non-terminal destination was wrapped: %T", w)
	}
}

// `hull logs` replays the guest's own console bytes onto the operator's
// terminal, long after the guest wrote them; the sequences work just as well
// from a log file as they do live.
func TestLogsGoThroughTheSameFilter(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "log")
	if err := os.WriteFile(logFile, []byte("boot ok\x1b]52;c;?\x07\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := readLogs(termfilter.NewWriter(&out), logFile, false, -1); err != nil {
		t.Fatalf("logs: %v", err)
	}
	if strings.Contains(out.String(), "\x1b]52") {
		t.Fatalf("the log replayed a clipboard query: %q", out.String())
	}
	if !strings.Contains(out.String(), "boot ok") {
		t.Fatalf("the log text itself was lost: %q", out.String())
	}
}

// Guest-supplied text that hull puts into an error message reaches the
// terminal through fatal(), which does no filtering of its own.
func TestGuestSuppliedErrorTextIsSanitised(t *testing.T) {
	raw := "boom \x1b]52;c;?\x07 done"
	got := sanitizeGuestText(raw)
	if strings.Contains(got, "\x1b]") || strings.Contains(got, "\x07") {
		t.Errorf("guest text kept its escapes: %q", got)
	}
	if !strings.Contains(got, "boom") || !strings.Contains(got, "done") {
		t.Errorf("guest text lost its readable content: %q", got)
	}
}
