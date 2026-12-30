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

package netgw

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// unixDir is a short directory for a socket: t.TempDir is too long for one on
// macOS.
func unixDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "hull-fw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// listenPlain stands in for the command's claim of a socket, which has tests
// of its own: it binds, and refuses a path that something holds.
func listenPlain(path string) (net.Listener, error) { return net.Listen("unix", path) }

// unixForwards is the bookkeeping alone, with the guest replaced by dial.
func unixForwards(t *testing.T, dial dialGuestFunc) *forwards {
	t.Helper()
	s := newForwards(nil, dial, listenPlain)
	t.Cleanup(s.closeAllUnix)
	return s
}

// guestAt dials a listener on the host in place of the guest, and records the
// address the forward asked for.
func guestAt(l net.Listener, asked chan<- string) dialGuestFunc {
	return func(ctx context.Context, addr string) (net.Conn, error) {
		asked <- addr
		var d net.Dialer
		return d.DialContext(ctx, "tcp", l.Addr().String())
	}
}

func dialUnix(t *testing.T, path string) *net.UnixConn {
	t.Helper()
	c, err := net.Dial("unix", path)
	if err != nil {
		t.Fatalf("dial %s: %v", path, err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	return c.(*net.UnixConn)
}

// A client that sends its request and closes its side still reads the reply,
// and the guest sees the end of the request.
func TestUnixForwardCarriesBothWaysAndHalfCloses(t *testing.T) {
	guest, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = guest.Close() }()
	go func() {
		c, err := guest.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		b, _ := io.ReadAll(c)
		_, _ = c.Write(append([]byte("got "), b...))
	}()
	asked := make(chan string, 1)
	s := unixForwards(t, guestAt(guest, asked))
	path := filepath.Join(unixDir(t), "db.sock")
	want := Forward{Protocol: "unix", Local: path, Remote: "10.87.0.2:5432"}
	if got, err := s.expose(want); err != nil || got != want {
		t.Fatalf("expose = %+v, %v", got, err)
	}

	c := dialUnix(t, path)
	if _, err := c.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if err := c.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(c)
	if err != nil || string(b) != "got hello" {
		t.Fatalf("read %q, %v", b, err)
	}
	if addr := <-asked; addr != want.Remote {
		t.Fatalf("the forward dialed %s, want %s", addr, want.Remote)
	}
}

// A guest that refuses closes the host's end rather than leaving it to wait,
// and the forward goes on serving.
func TestUnixForwardClosesWhenTheGuestDoesNotAnswer(t *testing.T) {
	s := unixForwards(t, func(context.Context, string) (net.Conn, error) {
		return nil, errors.New("refused")
	})
	path := filepath.Join(unixDir(t), "db.sock")
	if _, err := s.expose(Forward{Protocol: "unix", Local: path, Remote: "10.87.0.2:5432"}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if b, err := io.ReadAll(dialUnix(t, path)); err != nil || len(b) != 0 {
			t.Fatalf("read %q, %v, want a clean end", b, err)
		}
	}
}

// The dial goes through the gateway's own netstack, to the guest on its
// switch. The guest here never accepts: the SYN reaching it is what is checked.
func TestUnixForwardReachesTheVirtualNetwork(t *testing.T) {
	path := filepath.Join(unixDir(t), "db.sock")
	n, err := New(Config{
		MTU:               1500,
		Subnet:            testSubnet,
		GatewayIP:         testGatewayIP,
		GatewayMacAddress: testGatewayMA,
		ListenUnix:        listenPlain,
		Forwards:          []Forward{{Protocol: "unix", Local: path, Remote: testGuestIP + ":80"}},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(n.Close)
	defer n.CloseUnixForwards()
	guest := joinAs(t, n, testGuestMA, testGuestIP)
	dialUnix(t, path)
	guest.await(t, "a SYN to the guest", isSYNTo(guest.mac))
}

// Without a way to bind a guarded socket the gateway makes none, rather than
// fall back to one whose mode the umask gives.
func TestUnixForwardIsRefusedWithoutAListener(t *testing.T) {
	path := filepath.Join(unixDir(t), "db.sock")
	_, err := forwardNetwork(t).Expose(Forward{Protocol: "unix", Local: path, Remote: "10.87.0.2:80"})
	if !errors.Is(err, ErrForwardInvalid) {
		t.Fatalf("Expose = %v, want ErrForwardInvalid", err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the refused forward left %s: %v", path, err)
	}
}

func TestUnixForwardConflictsAndWithdrawal(t *testing.T) {
	s := unixForwards(t, func(context.Context, string) (net.Conn, error) { return nil, errors.New("unused") })
	dir := unixDir(t)
	f := Forward{Protocol: "unix", Local: filepath.Join(dir, "db.sock"), Remote: "10.87.0.2:5432"}
	if _, err := s.expose(f); err != nil {
		t.Fatal(err)
	}
	again := f
	again.Remote = "10.87.0.3:5432"
	if _, err := s.expose(again); !errors.Is(err, ErrForwardExists) {
		t.Fatalf("a second forward on the path = %v, want ErrForwardExists", err)
	}

	// A file the gateway did not make is a conflict, and it is not removed.
	file := filepath.Join(dir, "notes")
	if err := os.WriteFile(file, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.expose(Forward{Protocol: "unix", Local: file, Remote: f.Remote}); !errors.Is(err, ErrForwardExists) {
		t.Fatalf("a forward on a file = %v, want ErrForwardExists", err)
	}
	if b, err := os.ReadFile(file); err != nil || string(b) != "mine" {
		t.Fatalf("the file is %q, %v", b, err)
	}

	// A directory that is not there is no conflict: retrying another name
	// beside it would not help.
	_, err := s.expose(Forward{Protocol: "unix", Local: filepath.Join(dir, "none", "s"), Remote: f.Remote})
	if err == nil || errors.Is(err, ErrForwardExists) {
		t.Fatalf("a forward in a missing directory = %v", err)
	}

	if got := s.list(); len(got) != 1 || got[0] != f {
		t.Fatalf("list = %+v, want only %+v", got, f)
	}
	if gone, err := s.unexpose("unix", f.Local); err != nil || gone != f {
		t.Fatalf("unexpose = %+v, %v", gone, err)
	}
	if _, err := os.Lstat(f.Local); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the withdrawn forward left its socket: %v", err)
	}
	if _, err := s.unexpose("unix", f.Local); !errors.Is(err, ErrForwardNotFound) {
		t.Fatalf("a second unexpose = %v, want ErrForwardNotFound", err)
	}
	if _, err := s.expose(f); err != nil {
		t.Fatalf("the path cannot be used again: %v", err)
	}
}

// The files outlive the process, so the gateway removes them on its way out
// and takes no new one after that.
func TestCloseUnixForwardsLeavesNoSocket(t *testing.T) {
	s := unixForwards(t, func(context.Context, string) (net.Conn, error) { return nil, errors.New("unused") })
	dir := unixDir(t)
	for _, name := range []string{"a", "b"} {
		if _, err := s.expose(Forward{Protocol: "unix", Local: filepath.Join(dir, name), Remote: "10.87.0.2:80"}); err != nil {
			t.Fatal(err)
		}
	}
	s.closeAllUnix()
	if _, err := s.expose(Forward{Protocol: "unix", Local: filepath.Join(dir, "c"), Remote: "10.87.0.2:80"}); err == nil {
		t.Fatal("a closed gateway took a forward")
	}
	left, err := os.ReadDir(dir)
	if err != nil || len(left) != 0 {
		t.Fatalf("left behind: %v, %v", left, err)
	}
	if got := s.list(); len(got) != 0 {
		t.Fatalf("still listed: %+v", got)
	}
}

// A gateway that cannot install one of its forwards does not start, so nothing
// is left to remove the sockets of the ones before it.
func TestNewLeavesNoSocketWhenALaterForwardFails(t *testing.T) {
	dir := unixDir(t)
	held := filepath.Join(dir, "held")
	if err := os.WriteFile(held, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	first := filepath.Join(dir, "first")
	bound := false
	_, err := New(Config{
		MTU:               1500,
		Subnet:            testSubnet,
		GatewayIP:         testGatewayIP,
		GatewayMacAddress: testGatewayMA,
		ListenUnix: func(path string) (net.Listener, error) {
			l, err := listenPlain(path)
			bound = bound || err == nil
			return l, err
		},
		Forwards: []Forward{
			{Protocol: "unix", Local: first, Remote: "10.87.0.2:80"},
			{Protocol: "unix", Local: held, Remote: "10.87.0.2:81"},
		},
	})
	if !errors.Is(err, ErrForwardExists) {
		t.Fatalf("New: %v is not ErrForwardExists", err)
	}
	if !bound {
		t.Fatal("the first forward was never bound, so this shows nothing")
	}
	if _, err := os.Lstat(first); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the socket of the first forward is still there: %v", err)
	}
}
