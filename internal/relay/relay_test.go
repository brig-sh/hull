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

package relay

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHelloRoundTrips(t *testing.T) {
	var b bytes.Buffer
	if err := WriteHello(&b, 8443); err != nil {
		t.Fatal(err)
	}
	b.WriteString("payload")
	port, err := ReadHello(&b)
	if err != nil || port != 8443 {
		t.Fatalf("ReadHello = %d, %v", port, err)
	}
	if rest, _ := io.ReadAll(&b); string(rest) != "payload" {
		t.Errorf("ReadHello took bytes past the line: left %q", rest)
	}
}

func TestHelloRefusesWhatIsNotOne(t *testing.T) {
	for _, in := range []string{
		"HULL-RELAY/1 0\n", "HULL-RELAY/1 65536\n", "HULL-RELAY/1 080\n", "HULL-RELAY/1 +80\n",
		"HULL-RELAY/2 80\n", "GET / HTTP/1.1\n", "HULL-RELAY/1 " + strings.Repeat("9", 40) + "\n",
		"HULL-RELAY/1 80", "",
	} {
		if port, err := ReadHello(strings.NewReader(in)); err == nil {
			t.Errorf("ReadHello(%q) = %d, want an error", in, port)
		}
	}
	for _, p := range []int{0, -1, 70000} {
		if err := WriteHello(io.Discard, p); err == nil {
			t.Errorf("WriteHello(%d) wrote", p)
		}
	}
}

func TestAddressIsLoopbackAndNotTheHosts(t *testing.T) {
	seen := map[string]bool{}
	for _, id := range []string{"a", "b", "box", "agent-1", "agent-2"} {
		a := Address(id)
		ip := net.ParseIP(a)
		if ip == nil || !ip.IsLoopback() || a == "127.0.0.1" {
			t.Errorf("Address(%q) = %q, want a loopback address other than 127.0.0.1", id, a)
		}
		if Address(id) != a {
			t.Errorf("Address(%q) is not stable", id)
		}
		seen[a] = true
	}
	if len(seen) != 5 {
		t.Errorf("five ids gave %d addresses", len(seen))
	}
}

func shortSock(t *testing.T, name string) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "rl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, name)
}

// A connection to the container half reaches the host's service through the
// socket, both ways, and a half-close travels with it.
func TestRelayCarriesAConnection(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = svc.Close() }()
	go func() {
		c, err := svc.Accept()
		if err != nil {
			return
		}
		in, _ := io.ReadAll(c)
		_, _ = c.Write([]byte("echo:" + string(in)))
		_ = c.Close()
	}()
	port := svc.Addr().(*net.TCPAddr).Port

	sock := shortSock(t, SocketName(port))
	ul, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = ServeHost(ctx, ul, port, DialHostPort(port)) }()
	front, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = ServeContainer(ctx, front, sock, port) }()

	c, err := net.Dial("tcp", front.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	_ = c.(*net.TCPConn).CloseWrite()
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	got, _ := io.ReadAll(c)
	if string(got) != "echo:hello" {
		t.Fatalf("through the relay: %q, want echo:hello", got)
	}
}

// The host half connects nowhere for a connection whose hello names a port
// other than its socket's.
func TestHostHalfDropsAnotherPort(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dialed := make(chan struct{}, 1)
	sock := shortSock(t, "p1.sock")
	ul, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		_ = ServeHost(ctx, ul, 1, func() (net.Conn, error) {
			dialed <- struct{}{}
			return nil, io.EOF
		})
	}()
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteHello(c, 22); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Error("the host half kept a connection that named another port")
	}
	select {
	case <-dialed:
		t.Fatal("the host half dialled for a connection that named another port")
	case <-time.After(200 * time.Millisecond):
	}
}
