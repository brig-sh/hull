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

//go:build darwin || linux || windows

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/brig-sh/hull/internal/netgw"
	"github.com/brig-sh/hull/pkg/store"
)

// A process instance on macOS or Windows has no network interface the
// gateway's switch could serve. It joins the gateway as a proxy member
// instead, over the same control socket a VMM sends its descriptor on.
//
// The instance writes proxyJoinByte with no descriptor, then its name and a
// newline. The gateway answers `ok 127.0.0.1:<port>` and serves an HTTP
// proxy on that port under its egress policy, or answers `error <msg>`. The
// member, its listener included, lives as long as the connection: the
// instance holds it for its whole life, from hull's init on macOS and from
// hull or `hull __process-host` on Windows. The gateway sends nothing after
// the reply, so the holder reads the connection to learn of the gateway's
// end, and stops the instance then (watchProxyMember): once the listener is
// gone another local process could take the port the sandbox still allows.

// proxyJoinByte is the first byte of a proxy member's join.
const proxyJoinByte = 'P'

// proxyJoinTimeout bounds each step of a join: the dial, the name line and
// the reply.
const proxyJoinTimeout = 5 * time.Second

// proxyJoinLineMax is the longest name or reply line a join accepts, without
// its newline.
const proxyJoinLineMax = 256

// errJoinLineTooLong is a name or reply line over proxyJoinLineMax bytes.
var errJoinLineTooLong = fmt.Errorf("the line is longer than %d bytes", proxyJoinLineMax)

// joinGatewayProxy joins the gateway at sock as the proxy member name. It
// returns the open connection, which the caller holds for the member's
// lifetime, and the proxy's address.
func joinGatewayProxy(sock, name string) (net.Conn, string, error) {
	if err := store.ValidateInstanceID(name); err != nil {
		return nil, "", fmt.Errorf("gateway %s: proxy member: %w", sock, err)
	}
	if err := verifyControlSocket(sock); err != nil {
		return nil, "", err
	}
	conn, err := net.DialTimeout("unix", sock, proxyJoinTimeout)
	if err != nil {
		return nil, "", fmt.Errorf("gateway %s: proxy member %s: %w", sock, name, err)
	}
	addr, err := proxyJoin(conn, name)
	if err != nil {
		_ = conn.Close()
		return nil, "", fmt.Errorf("gateway %s: proxy member %s: %w", sock, name, err)
	}
	return conn, addr, nil
}

// proxyJoin sends the join for name on conn and returns the address in the
// gateway's reply.
func proxyJoin(conn net.Conn, name string) (string, error) {
	if err := conn.SetDeadline(time.Now().Add(proxyJoinTimeout)); err != nil {
		return "", err
	}
	if _, err := io.WriteString(conn, string(proxyJoinByte)+name+"\n"); err != nil {
		return "", err
	}
	reply, err := readJoinLine(conn)
	if err != nil {
		return "", fmt.Errorf("no reply from the gateway: %w", err)
	}
	if msg, ok := strings.CutPrefix(reply, "error "); ok {
		return "", fmt.Errorf("the gateway refused the join: %s", msg)
	}
	addr, ok := strings.CutPrefix(reply, "ok ")
	if !ok {
		return "", fmt.Errorf("the gateway replied %q", reply)
	}
	if _, err := netip.ParseAddrPort(addr); err != nil {
		return "", fmt.Errorf("the gateway replied with an address that does not parse: %w", err)
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return "", err
	}
	return addr, nil
}

// serveProxyJoin serves the join on conn, whose proxyJoinByte the caller
// has read, and the proxy member it starts. It returns when the member ends,
// which is when a read on conn fails or ctx is done.
func serveProxyJoin(ctx context.Context, vn *netgw.Network, conn net.Conn) {
	defer func() { _ = conn.Close() }()

	_ = conn.SetDeadline(time.Now().Add(proxyJoinTimeout))
	name, err := readJoinLine(conn)
	if err == nil {
		err = store.ValidateInstanceID(name)
	}
	if err != nil {
		log.WithError(err).Warn("gateway: proxy member join refused")
		_, _ = fmt.Fprintf(conn, "error %s\n", oneLine(err.Error()))
		return
	}
	ln, guard, err := listenProxy()
	if err != nil {
		log.WithError(err).Warnf("gateway: proxy member %s: cannot listen", name)
		_, _ = fmt.Fprintf(conn, "error %s\n", oneLine(err.Error()))
		return
	}
	defer func() {
		if guard != nil {
			_ = guard.Close()
		}
	}()
	if _, err := fmt.Fprintf(conn, "ok %s\n", ln.Addr()); err != nil {
		_ = ln.Close()
		log.WithError(err).Debugf("gateway: proxy member %s left before the reply", name)
		return
	}
	_ = conn.SetDeadline(time.Time{})

	memberCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	// The instance sends nothing after its name and holds conn for as long
	// as it runs, so a read that returns means the instance is gone.
	go func() {
		defer cancel()
		one := make([]byte, 1)
		for {
			if _, err := conn.Read(one); err != nil {
				return
			}
		}
	}()

	log.Debugf("gateway: proxy member %s joined on %s", name, ln.Addr())
	if err := vn.AcceptProxy(memberCtx, ln, name); err != nil {
		log.WithError(err).Debugf("gateway: proxy member %s ended", name)
	}
	log.Debugf("gateway: proxy member %s left", name)
}

// watchProxyMember calls lost once if the gateway ends the proxy member whose
// connection is conn, which is when a read on conn returns. It returns a
// function that ends the watch without calling lost and closes conn; call it
// to leave the member.
func watchProxyMember(conn net.Conn, lost func()) (leave func()) {
	var leaving atomic.Bool
	go func() {
		one := make([]byte, 1)
		for {
			if _, err := conn.Read(one); err != nil {
				if !leaving.Load() {
					lost()
				}
				return
			}
		}
	}()
	return sync.OnceFunc(func() {
		leaving.Store(true)
		_ = conn.Close()
	})
}

// readJoinLine reads one line of at most proxyJoinLineMax bytes from conn
// and returns it without the newline. It reads one byte at a time, so it
// consumes nothing after the newline.
func readJoinLine(conn net.Conn) (string, error) {
	var b strings.Builder
	one := make([]byte, 1)
	for b.Len() <= proxyJoinLineMax {
		if _, err := io.ReadFull(conn, one); err != nil {
			return "", err
		}
		if one[0] == '\n' {
			return b.String(), nil
		}
		b.WriteByte(one[0])
	}
	return "", errJoinLineTooLong
}

// oneLine replaces the newlines in s with spaces, so s fits in a reply line.
func oneLine(s string) string {
	return strings.ReplaceAll(s, "\n", " ")
}

// listenProxy listens on a loopback port for a proxy member. It also holds
// the same port on ::1 and refuses what arrives there. This hull's macOS
// sandbox allows the port on 127.0.0.1 alone, but the member may be the
// instance of an older hull, whose profile allowed it by the name
// localhost, which covers both loopbacks: a foreign listener on [::1]:port
// would be reachable from that sandbox without the proxy.
//
// A port taken on ::1 is given back and another one tried. The guard is nil
// only where the listen on ::1 says the host has no IPv6 loopback
// (errsNoIPv6Loopback), so nothing can listen there either. Any other error
// fails the join: the port would be handed out unguarded.
func listenProxy() (ln, guard net.Listener, err error) {
	return listenProxyWith(net.Listen)
}

// proxyPortTries is how many ports listenProxy tries before it gives up.
const proxyPortTries = 16

// listenProxyWith is listenProxy with listen in place of net.Listen.
func listenProxyWith(listen func(network, address string) (net.Listener, error)) (ln, guard net.Listener, err error) {
	for range proxyPortTries {
		ln, err = listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, nil, err
		}
		port := ln.Addr().(*net.TCPAddr).Port
		g6, err := listen("tcp", net.JoinHostPort("::1", strconv.Itoa(port)))
		switch {
		case err == nil:
			go func() {
				for {
					c, err := g6.Accept()
					if err != nil {
						return
					}
					_ = c.Close()
				}
			}()
			return ln, g6, nil
		case errors.Is(err, errAddrInUse):
			_ = ln.Close()
		case slices.ContainsFunc(errsNoIPv6Loopback, func(e error) bool { return errors.Is(err, e) }):
			return ln, nil, nil
		default:
			_ = ln.Close()
			return nil, nil, fmt.Errorf("hold the proxy's port %d on ::1: %w", port, err)
		}
	}
	return nil, nil, fmt.Errorf("no loopback port is free on both 127.0.0.1 and ::1 in %d tries", proxyPortTries)
}
