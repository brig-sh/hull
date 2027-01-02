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
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	log "github.com/sirupsen/logrus"
)

// A forward whose local end is a Unix socket on the host.
//
// A TCP forward on 127.0.0.1 answers every process on the machine, whoever
// runs it. A caller that wants one process of its own to reach a guest has no
// address to bind that only that process can open. A socket has a mode, so the
// file system decides who may connect.
//
// The forwarder upstream takes a Unix local too, and this does not use it. It
// removes whatever file is at the path before it binds, a regular file or
// another gateway's live socket included, and it leaves the socket with the
// mode the umask gives. Config.ListenUnix binds it instead.

// protocolUnix is the protocol of a forward from a Unix stream socket to a
// guest's TCP port.
const protocolUnix = "unix"

// maxUnixPath is what fits a sockaddr_un on macOS, the smaller of the two,
// without its trailing NUL.
const maxUnixPath = 103

// unixDialTimeout bounds the connect to the guest. A guest that is up answers
// or refuses at once. One that is gone answers nothing, and the host process
// on the socket would wait on it.
const unixDialTimeout = 5 * time.Second

// parseUnixLocal reads the local end of a unix forward: the socket's path.
//
// The path is the forward's key, so it has one spelling. A path that Clean
// would rewrite is refused rather than rewritten, because the caller goes on
// to dial what it wrote. A control character is refused because the path is
// logged.
func parseUnixLocal(path string) (string, error) {
	switch {
	case !filepath.IsAbs(path):
		return "", fmt.Errorf("%w: local address %q must be an absolute socket path", ErrForwardInvalid, path)
	case filepath.Clean(path) != path || path == "/":
		return "", fmt.Errorf("%w: local address %q is not a plain path, use %q", ErrForwardInvalid, path, filepath.Clean(path))
	case strings.IndexFunc(path, unicode.IsControl) >= 0:
		return "", fmt.Errorf("%w: local address %q holds a control character", ErrForwardInvalid, path)
	case len(path) > maxUnixPath:
		return "", fmt.Errorf("%w: local address %q is %d bytes, and a socket path fits %d",
			ErrForwardInvalid, path, len(path), maxUnixPath)
	}
	return path, nil
}

// dialGuestFunc opens a TCP connection to a guest, from inside the virtual
// network.
type dialGuestFunc func(ctx context.Context, addr string) (net.Conn, error)

// exposeUnix binds f's socket and starts serving it. The caller holds the
// lock, and has seen that the set holds no forward on the path.
func (s *forwards) exposeUnix(f Forward) error {
	if s.listenUnix == nil {
		return fmt.Errorf("%w: this gateway forwards from no Unix socket", ErrForwardInvalid)
	}
	l, err := s.listenUnix(f.Local)
	if err != nil {
		// A stale socket is cleared by the bind, so a path that still has
		// something at it is held: by a live socket, or by a file that is not
		// a socket and is not this gateway's to remove.
		if _, statErr := os.Lstat(f.Local); statErr == nil {
			return fmt.Errorf("%w: %s is held outside this gateway: %w", ErrForwardExists, f.Local, err)
		}
		return fmt.Errorf("cannot listen on %s: %w", f.Local, err)
	}
	s.unix[f.Local] = l
	go serveUnix(l, f, s.dial)
	return nil
}

// closeUnix stops the listener on path. Connections already open carry on, as
// they do when a TCP forward is withdrawn. The caller holds the lock.
func (s *forwards) closeUnix(path string) error {
	l := s.unix[path]
	delete(s.unix, path)
	if l == nil {
		return nil
	}
	return l.Close()
}

// closeAllUnix withdraws every unix forward, and refuses one asked for after
// it. A TCP listener goes with the process, and a socket's file does not, so
// a request still being served as the gateway stops must not leave one.
func (s *forwards) closeAllUnix() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listenUnix = nil
	for path := range s.unix {
		_ = s.closeUnix(path)
		delete(s.set, Forward{Protocol: protocolUnix, Local: path}.key())
	}
}

// acceptRetry is the pause after an accept that failed for a passing reason,
// such as the process being out of descriptors.
const acceptRetry = 50 * time.Millisecond

func serveUnix(l net.Listener, f Forward, dial dialGuestFunc) {
	for {
		c, err := l.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			log.WithError(err).Warnf("forward %s: accept", f)
			time.Sleep(acceptRetry)
			continue
		}
		go carryUnix(c, f, dial)
	}
}

// carryUnix connects one host connection to the guest and copies both ways.
//
// A guest that does not answer closes the host's end with nothing written.
func carryUnix(host net.Conn, f Forward, dial dialGuestFunc) {
	defer func() { _ = host.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), unixDialTimeout)
	guest, err := dial(ctx, f.Remote)
	cancel()
	if err != nil {
		log.WithError(err).Debugf("forward %s: the guest did not answer", f)
		return
	}
	defer func() { _ = guest.Close() }()
	done := make(chan struct{})
	go func() {
		defer close(done)
		copyHalf(guest, host)
	}()
	copyHalf(host, guest)
	<-done
}

// copyHalf copies src to dst until src ends, and passes the end on as a
// half-close, so a client that sends its request and closes its side still
// reads the reply. A copy that fails closes both, or the other direction would
// wait on a peer that is gone.
func copyHalf(dst, src net.Conn) {
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		_ = src.Close()
		return
	}
	if cw, ok := dst.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
}
