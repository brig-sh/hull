// Copyright (c) 2023-2026, Nubificus LTD
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package qmp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testGreeting = `{"QMP": {"version": {"qemu": {"major": 9, "minor": 1, "micro": 2}, "package": ""}, "capabilities": ["oob"]}}`

// fakeQEMU serves one QMP connection on a unix socket: it sends the greeting,
// then answers each request through reply and records the commands it saw.
type fakeQEMU struct {
	sock     string
	ln       net.Listener
	commands chan string
	done     chan error
}

func newFakeQEMU(t *testing.T, reply func(req qmpRequest) []string) *fakeQEMU {
	t.Helper()

	// Keep the path short: macOS limits unix socket paths to 104 bytes.
	dir, err := os.MkdirTemp("", "qmp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "q.sock")

	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	f := &fakeQEMU{sock: sock, ln: ln, commands: make(chan string, 16), done: make(chan error, 1)}
	go func() {
		f.done <- f.serve(reply)
	}()
	return f
}

func (f *fakeQEMU) serve(reply func(req qmpRequest) []string) error {
	conn, err := f.ln.Accept()
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	if _, err := fmt.Fprintln(conn, testGreeting); err != nil {
		return err
	}
	r := bufio.NewReader(conn)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			// The client closed the connection.
			return nil
		}
		var req qmpRequest
		if err := json.Unmarshal(line, &req); err != nil {
			return fmt.Errorf("bad request %q: %w", line, err)
		}
		f.commands <- req.Execute
		for _, out := range reply(req) {
			if _, err := fmt.Fprintln(conn, out); err != nil {
				return err
			}
		}
	}
}

// okReply answers every request with an empty return carrying its id.
func okReply(req qmpRequest) []string {
	return []string{fmt.Sprintf(`{"return": {}, "id": %d}`, req.ID)}
}

func TestDialNegotiatesCapabilitiesAndPowersDown(t *testing.T) {
	f := newFakeQEMU(t, func(req qmpRequest) []string {
		if req.Execute == "system_powerdown" {
			// An event may arrive before the reply; the client skips it.
			return []string{
				`{"event": "POWERDOWN", "data": {}}`,
				fmt.Sprintf(`{"return": {}, "id": %d}`, req.ID),
			}
		}
		return okReply(req)
	})

	c, err := Dial(f.sock, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if got := <-f.commands; got != "qmp_capabilities" {
		t.Fatalf("Dial must send qmp_capabilities first, sent %q", got)
	}
	if err := c.SystemPowerdown(); err != nil {
		t.Fatal(err)
	}
	if got := <-f.commands; got != "system_powerdown" {
		t.Fatalf("sent %q, want system_powerdown", got)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-f.done; err != nil {
		t.Fatal(err)
	}
}

func TestExecuteReportsQMPError(t *testing.T) {
	f := newFakeQEMU(t, func(req qmpRequest) []string {
		if req.Execute == "system_powerdown" {
			return []string{fmt.Sprintf(`{"error": {"class": "GenericError", "desc": "no"}, "id": %d}`, req.ID)}
		}
		return okReply(req)
	})

	c, err := Dial(f.sock, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()

	if err := c.SystemPowerdown(); err == nil || !strings.Contains(err.Error(), "system_powerdown failed") {
		t.Fatalf("got %v", err)
	}
}

func TestDialFailsWhenCapabilitiesAreRefused(t *testing.T) {
	f := newFakeQEMU(t, func(req qmpRequest) []string {
		return []string{fmt.Sprintf(`{"error": {"class": "CommandNotFound", "desc": "no"}, "id": %d}`, req.ID)}
	})

	_, err := Dial(f.sock, time.Second)
	if err == nil || !strings.Contains(err.Error(), "failed to enable QMP capabilities") {
		t.Fatalf("got %v", err)
	}
}

func TestDialFailsWithoutSocket(t *testing.T) {
	_, err := Dial(filepath.Join(t.TempDir(), "missing.sock"), 100*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "failed to connect to QMP socket") {
		t.Fatalf("got %v", err)
	}
}
