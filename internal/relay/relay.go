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

// Package relay carries a process instance's loopback connections on
// Windows out of its AppContainer to the host.
//
// An AppContainer with no capabilities reaches no loopback listener of the
// host's, and the loopback exemption Windows offers opens every port at
// once. It can reach a loopback listener in its own container, and an
// AF_UNIX socket whose access list names its SID. So the relay has two
// halves. The container half runs inside the instance's AppContainer: it
// listens on a loopback address for each allowed port, and carries each
// connection to the socket for that port. The host half listens on those
// sockets, outside the container, and connects each one to the port on the
// host's 127.0.0.1. Only the ports the run allowed have a socket, and a
// connection that names another port is dropped.
//
// Each connection to a socket opens with one line, "HULL-RELAY/1 <port>\n",
// so the host half checks which port the container half meant before it
// connects anywhere.
package relay

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// helloPrefix starts the line a connection to a relay socket opens with.
const helloPrefix = "HULL-RELAY/1 "

// maxHello bounds the hello line, so a peer cannot make the host half read
// without end.
const maxHello = 32

// WriteHello writes the line that opens a connection for port.
func WriteHello(w io.Writer, port int) error {
	if port < 1 || port > 65535 {
		return fmt.Errorf("relay: port %d out of range", port)
	}
	_, err := io.WriteString(w, helloPrefix+strconv.Itoa(port)+"\n")
	return err
}

// ReadHello reads the opening line and returns its port. It reads one byte
// at a time, so nothing past the line is taken from r.
func ReadHello(r io.Reader) (int, error) {
	var line []byte
	b := make([]byte, 1)
	for {
		if _, err := io.ReadFull(r, b); err != nil {
			return 0, fmt.Errorf("relay: reading the hello: %w", err)
		}
		if b[0] == '\n' {
			break
		}
		line = append(line, b[0])
		if len(line) > maxHello {
			return 0, errors.New("relay: hello line too long")
		}
	}
	s, ok := strings.CutPrefix(string(line), helloPrefix)
	if !ok {
		return 0, fmt.Errorf("relay: bad hello %q", line)
	}
	port, err := strconv.Atoi(s)
	if err != nil || port < 1 || port > 65535 || strconv.Itoa(port) != s {
		return 0, fmt.Errorf("relay: bad port in hello %q", line)
	}
	return port, nil
}

// SocketName is the name of port's relay socket in the instance's relay
// directory.
func SocketName(port int) string { return "p" + strconv.Itoa(port) + ".sock" }

// Address is the loopback address the container half of instance id listens
// on: 127.x.y.z, from a hash of the id, and never 127.0.0.1. Ports are one
// namespace for the whole machine, so the container half cannot listen on
// 127.0.0.1:N while the host's own service holds it, which is the very
// service it is there to reach. An address of the instance's own keeps two
// instances that allow the same port apart.
func Address(id string) string {
	sum := sha256.Sum256([]byte(id))
	x, y, z := sum[0], sum[1], sum[2]
	if x == 0 && y == 0 && z <= 1 {
		z = 2
	}
	if z == 0 || z == 255 {
		z = 2 + z%200
	}
	return fmt.Sprintf("127.%d.%d.%d", x, y, z)
}

// pipe copies both ways between a and b until both directions end, then
// closes both.
func pipe(a, b net.Conn) {
	var wg sync.WaitGroup
	half := func(dst, src net.Conn) {
		defer wg.Done()
		_, _ = io.Copy(dst, src)
		if cw, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		} else {
			_ = dst.Close()
		}
	}
	wg.Add(2)
	go half(a, b)
	go half(b, a)
	wg.Wait()
	_ = a.Close()
	_ = b.Close()
}

// ServeContainer is the container half for one port: it accepts on ln and
// carries each connection to the relay socket sock, opening it with the
// hello for port. It returns when ln is closed or ctx ends.
func ServeContainer(ctx context.Context, ln net.Listener, sock string, port int) error {
	stop := context.AfterFunc(ctx, func() { _ = ln.Close() })
	defer stop()
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		go func() {
			out, err := net.DialTimeout("unix", sock, 10*time.Second)
			if err != nil {
				_ = c.Close()
				return
			}
			if err := WriteHello(out, port); err != nil {
				_ = c.Close()
				_ = out.Close()
				return
			}
			pipe(c, out)
		}()
	}
}

// ServeHost is the host half for one port: it accepts on ul, the port's
// relay socket, checks each connection's hello names port, and connects it
// with dial. A connection whose hello is wrong or late is closed. It returns
// when ul is closed or ctx ends.
func ServeHost(ctx context.Context, ul net.Listener, port int, dial func() (net.Conn, error)) error {
	stop := context.AfterFunc(ctx, func() { _ = ul.Close() })
	defer stop()
	for {
		c, err := ul.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		go func() {
			_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
			got, err := ReadHello(c)
			if err != nil || got != port {
				_ = c.Close()
				return
			}
			_ = c.SetReadDeadline(time.Time{})
			out, err := dial()
			if err != nil {
				_ = c.Close()
				return
			}
			// The hello was read one byte at a time, so nothing past it was
			// taken, and the connection is copied as it is.
			pipe(c, out)
		}()
	}
}

// DialHostPort returns a dial to 127.0.0.1:port on the host.
func DialHostPort(port int) func() (net.Conn, error) {
	return func() (net.Conn, error) {
		return net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 10*time.Second)
	}
}
