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
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"sync"
)

// A gateway claims each socket path it binds: it holds a lock on a file
// beside the socket, <socket>.claim, from before it decides an old socket is
// stale until after it has removed its own. lockSocketClaim and
// unlockSocketClaim are per OS: flock on unix, LockFileEx on Windows.

// claimedListener is a listener on a socket this process claimed. It holds
// the claim's lock until it is closed.
type claimedListener struct {
	*net.UnixListener
	path    string
	lock    *os.File
	keep    bool
	release sync.Once
}

// newClaimedListener wraps l, a listener whose socket is at path, with the
// claim lock. The listener's own unlink is turned off: l may be bound at a
// staging name, and Close removes path itself, by name, while it still holds
// the claim.
func newClaimedListener(l *net.UnixListener, path string, lock *os.File) *claimedListener {
	l.SetUnlinkOnClose(false)
	return &claimedListener{UnixListener: l, path: path, lock: lock}
}

// SetUnlinkOnClose sets whether Close removes the socket. It does by default.
func (l *claimedListener) SetUnlinkOnClose(unlink bool) { l.keep = !unlink }

// Close closes the listener, removes the socket and only then gives up the
// claim. Anything removed after the claim is free can be the socket of the
// next gateway to claim the path.
//
// It can be called more than once, and at once: an http.Server closes the
// API listener when it stops, and the gateway closes it again on its way out.
func (l *claimedListener) Close() error {
	err := l.UnixListener.Close()
	l.release.Do(func() {
		if !l.keep {
			if rmErr := os.Remove(l.path); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) && err == nil {
				err = rmErr
			}
		}
		unlockSocketClaim(l.lock)
		socketClaimReleased(l.path)
	})
	return err
}

// socketClaimReleased runs once a claimed listener has given up its claim.
// Tests replace it to claim the path again in that gap.
var socketClaimReleased = func(string) {}

// socketClaimSuffix names the claim file beside a socket. Not ".lock": brig
// takes a blocking flock on <gateway socket>.lock around starting and
// stopping its shared gateway, and a gateway holding that file for its whole
// life would have brig wait on it forever.
const socketClaimSuffix = ".claim"

// checkClaimableSocketPath refuses path before its claim file is made, so a
// path that can never be claimed leaves no <path>.claim behind: one too long
// to bind, or one that holds something other than a socket. An error from
// Lstat is left to the claim, which reports it. clearStaleUnixSocket checks
// the path again under the claim, where removing a stale socket is safe.
//
// # Errors
//
// Returns an error naming the path, for a path too long to bind or one that
// holds something other than a socket.
func checkClaimableSocketPath(what, path, remedy string) error {
	if err := checkUnixSocketPathRemedy(what, path, remedy); err != nil {
		return err
	}
	if info, err := os.Lstat(path); err == nil && info.Mode().Type() != fs.ModeSocket {
		return notASocketError(what, path)
	}
	return nil
}

// notASocketError is the refusal of a socket path that holds something else.
func notASocketError(what, path string) error {
	return fmt.Errorf("%s is not a socket, so it is not a gateway's to remove; "+
		"pick another path for the %s socket", path, what)
}

// staleSocketFound runs once clearStaleUnixSocket has found nobody listening
// at path, before it removes the socket. Tests replace it to run a second
// claimant in that gap.
var staleSocketFound = func(string) {}
