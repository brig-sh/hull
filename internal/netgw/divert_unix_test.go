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

//go:build !windows

package netgw

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip/header"
)

// cutRequest and cutReply are what a guest sends and what the socket owner
// writes before it stops partway through the reply.
const (
	cutRequest = "GET / HTTP/1.1\r\nHost: brig.internal\r\n\r\n"
	cutReply   = "HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\nthe first part"
)

// ownerSocketEnv names the socket TestDivertOwnerProcess listens on.
const ownerSocketEnv = "HULL_TEST_DIVERT_OWNER_SOCKET"

// TestDivertOwnerProcess is the socket owner that TestDivertCutReplyEndsInAFIN
// kills. It runs in a child of the test binary, and skips anywhere else.
func TestDivertOwnerProcess(t *testing.T) {
	path := os.Getenv(ownerSocketEnv)
	if path == "" {
		t.Skip("run by TestDivertCutReplyEndsInAFIN")
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen on %s: %v", path, err)
	}
	fmt.Println("ready")
	conn, err := ln.Accept()
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	r := bufio.NewReader(conn)
	if _, err := r.ReadString('\n'); err != nil {
		t.Fatalf("read the preamble: %v", err)
	}
	if _, err := io.ReadFull(r, make([]byte, len(cutRequest))); err != nil {
		t.Fatalf("read the request: %v", err)
	}
	if _, err := io.WriteString(conn, cutReply); err != nil {
		t.Fatalf("write the reply: %v", err)
	}
	_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
}

// startOwnerProcess runs TestDivertOwnerProcess on a fresh socket. It returns
// the socket's path once the owner listens, and a function that checks the
// owner was killed.
func startOwnerProcess(t *testing.T) (string, func(t *testing.T)) {
	t.Helper()
	path := filepath.Join(shortDir(t), "p.sock")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestDivertOwnerProcess$")
	cmd.Env = append(os.Environ(), ownerSocketEnv+"="+path)
	cmd.Stdout = w
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the owner: %v", err)
	}
	_ = w.Close()
	exited := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = cmd.Wait()
		close(exited)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-exited
		_ = r.Close()
	})

	ready := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(r).ReadString('\n')
		ready <- line
	}()
	select {
	case line := <-ready:
		if line != "ready\n" {
			t.Fatalf("the owner said %q, want ready", line)
		}
	case <-time.After(replyWait):
		t.Fatal("the owner did not start")
	}

	return path, func(t *testing.T) {
		t.Helper()
		select {
		case <-exited:
		case <-time.After(replyWait):
			t.Fatal("the owner is still running")
		}
		var exit *exec.ExitError
		if !errors.As(waitErr, &exit) {
			t.Fatalf("the owner ended with %v, want SIGKILL", waitErr)
		}
		if ws, ok := exit.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
			t.Fatalf("the owner ended with %v, want SIGKILL", waitErr)
		}
	}
}

// The gateway cannot tell a reply the owner stopped partway through from a
// finished one, so the guest gets a FIN either way. See relay.
func TestDivertCutReplyEndsInAFIN(t *testing.T) {
	tests := []struct {
		name  string
		owner func(t *testing.T) (path string, cut func(t *testing.T))
	}{
		{"owner closes", func(t *testing.T) (string, func(*testing.T)) {
			owner := newSocketOwner(t)
			return owner.path, func(t *testing.T) {
				got := owner.next(t)
				if read := got.readN(t, len(cutRequest)); read != cutRequest {
					t.Fatalf("the socket read %q, want %q", read, cutRequest)
				}
				if _, err := io.WriteString(got.conn, cutReply); err != nil {
					t.Fatalf("write the reply: %v", err)
				}
				_ = got.conn.Close()
			}
		}},
		{"owner is killed", func(t *testing.T) (string, func(*testing.T)) {
			return startOwnerProcess(t)
		}},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path, cut := tc.owner(t)
			n, _ := divertNetwork(t, nil, nil, testDst4+":443="+path)
			m := join(t, n)

			client := newTCPClient(m, testDst4, 443, uint16(40110+i))
			if !client.connect(t) {
				t.Fatal("the diverted connection was refused")
			}
			client.m.send(t, client.segment(t, header.TCPFlagPsh|header.TCPFlagAck, []byte(cutRequest)))
			client.seq += uint32(len(cutRequest))
			cut(t)

			data, flags := client.receiveUntil(t, header.TCPFlagRst|header.TCPFlagFin)
			if flags&header.TCPFlagRst != 0 {
				t.Fatalf("the guest got a reset, want a FIN")
			}
			if data != cutReply {
				t.Fatalf("the guest received %q, want %q", data, cutReply)
			}
		})
	}
}

// waitUnread waits until conn has at least n bytes queued that nobody has
// read.
func waitUnread(t *testing.T, conn *net.UnixConn, n int) {
	t.Helper()
	raw, err := conn.SyscallConn()
	if err != nil {
		t.Fatalf("SyscallConn: %v", err)
	}
	buf := make([]byte, n)
	for deadline := time.Now().Add(replyWait); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		queued := 0
		_ = raw.Control(func(fd uintptr) {
			queued, _, _ = syscall.Recvfrom(int(fd), buf, syscall.MSG_PEEK)
		})
		if queued >= n {
			return
		}
	}
	t.Fatalf("%d bytes never reached the socket", n)
}

// Linux reports ECONNRESET to the gateway when the owner closes with some of
// the guest's bytes unread, and the guest gets a reset. macOS reports a clean
// EOF, and the guest gets a FIN.
func TestDivertOwnerClosingWithUnreadBytes(t *testing.T) {
	path := filepath.Join(shortDir(t), "u.sock")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatalf("listen on %s: %v", path, err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	conns := make(chan *net.UnixConn, 1)
	go func() {
		if conn, err := ln.AcceptUnix(); err == nil {
			conns <- conn
		}
	}()
	n, _ := divertNetwork(t, nil, nil, testDst4+":443="+path)
	m := join(t, n)

	client := newTCPClient(m, testDst4, 443, 40112)
	if !client.connect(t) {
		t.Fatal("the diverted connection was refused")
	}
	var conn *net.UnixConn
	select {
	case conn = <-conns:
	case <-time.After(replyWait):
		t.Fatal("nothing arrived on the divert socket")
	}
	client.m.send(t, client.segment(t, header.TCPFlagPsh|header.TCPFlagAck, []byte(cutRequest)))
	client.seq += uint32(len(cutRequest))
	waitUnread(t, conn, len(preambleFor(testDst4, 443, 40112))+len(cutRequest))
	if _, err := io.WriteString(conn, cutReply); err != nil {
		t.Fatalf("write the reply: %v", err)
	}
	_ = conn.Close()

	data, flags := client.receiveUntil(t, header.TCPFlagRst|header.TCPFlagFin)
	if runtime.GOOS == "linux" {
		if flags&header.TCPFlagRst == 0 {
			t.Fatalf("the guest got flags %v, want a reset", flags)
		}
		return
	}
	if flags&header.TCPFlagRst != 0 {
		t.Fatalf("the guest got a reset, want a FIN")
	}
	if data != cutReply {
		t.Fatalf("the guest received %q, want %q", data, cutReply)
	}
}

func TestParseDivertsReadsTheFlagGrammar(t *testing.T) {
	got, err := ParseDiverts([]string{
		"API.Example.com.:443=/run/brig/s1/divert.sock",
		"93.184.216.34:8443=/tmp/a/../b.sock",
		"[::ffff:1.2.3.4]:443=/tmp/mapped.sock",
		"169.254.170.2:80=/tmp/link-local.sock",
	})
	if err != nil {
		t.Fatalf("ParseDiverts: %v", err)
	}
	want := []Divert{
		{Host: "api.example.com", Port: 443, Socket: "/run/brig/s1/divert.sock"},
		{Host: "93.184.216.34", Port: 8443, Socket: "/tmp/b.sock"},
		{Host: "1.2.3.4", Port: 443, Socket: "/tmp/mapped.sock"},
		{Host: "169.254.170.2", Port: 80, Socket: "/tmp/link-local.sock"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d diverts, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("divert %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestParseDivertsRefusesWhatCannotBeMatched(t *testing.T) {
	tests := []struct {
		name   string
		values []string
		want   string
	}{
		{"no socket", []string{"api.example.com:443"}, "expected host:port=socket"},
		{"no port", []string{"api.example.com=/tmp/s"}, "expected host:port=socket"},
		{"port zero", []string{"api.example.com:0=/tmp/s"}, "not in 1-65535"},
		{"port too large", []string{"api.example.com:65536=/tmp/s"}, "not in 1-65535"},
		{"named port", []string{"api.example.com:https=/tmp/s"}, "not in 1-65535"},
		{"relative socket", []string{"api.example.com:443=divert.sock"}, "must be absolute"},
		{"empty socket", []string{"api.example.com:443="}, "must be absolute"},
		{"glob", []string{"*.example.com:443=/tmp/s"}, "neither a host name nor an IP"},
		{"empty host", []string{":443=/tmp/s"}, "neither a host name nor an IP"},
		{"zone", []string{"[fe80::1%en0]:443=/tmp/s"}, "zone"},
		{"IPv6", []string{"[2606:2800:220::1]:443=/tmp/s"}, "does not forward IPv6"},
		{"IPv6 link-local", []string{"[fe80::1]:443=/tmp/s"}, "does not forward IPv6"},
		{"duplicate", []string{"api.example.com:443=/tmp/a", "API.example.com.:443=/tmp/b"}, "diverted twice"},
		{"duplicate literal", []string{"1.2.3.4:443=/tmp/a", "[::ffff:1.2.3.4]:443=/tmp/b"}, "diverted twice"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseDiverts(tc.values)
			if err == nil {
				t.Fatal("accepted")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not say %q", err, tc.want)
			}
		})
	}
}

// The same host on two ports is two diverts.
func TestParseDivertsAcceptsOneHostOnTwoPorts(t *testing.T) {
	if _, err := ParseDiverts([]string{"api.example.com:443=/tmp/a", "api.example.com:8443=/tmp/a"}); err != nil {
		t.Fatalf("ParseDiverts: %v", err)
	}
}
