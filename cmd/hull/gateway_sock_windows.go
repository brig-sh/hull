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

//go:build windows

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/windows"

	"github.com/brig-sh/hull/pkg/store"
)

// claimUnixSocket listens on path, refusing to steal it from a live gateway.
// Windows has no mode bits on a socket file and a socket takes the access
// list of the directory it is created in, so the directory is made
// owner-only, or verified to be, before anything is bound, as it is for the
// API socket (see claimOwnerOnlyUnixSocket). The control socket and the
// stream socket beside it are where hvi members join the network, so a user
// who could connect to them could join it or answer for it.
//
// The three conclusive outcomes are the ones the unix build uses:
//
//	nothing at the path  there is nothing to remove
//	a connection works   another gateway owns the path
//	WSAECONNREFUSED      the socket outlived its listener, so it is stale
//
// A path that holds anything other than an AF_UNIX socket is never removed,
// and neither is a socket that could not be classified: a dial that fails
// for another reason does not show that nobody is listening.
//
// Windows does not remove the socket file when its listener closes or its
// process is killed, so a stale one is the normal state after a hard kill.
func claimUnixSocket(path string) (net.Listener, error) {
	if err := ownerOnlySocketDir(filepath.Dir(path), "gateway", "--socket"); err != nil {
		return nil, err
	}
	return claimSocketPath("gateway", path,
		"move the store to a shorter path (--store-dir) or use a shorter instance name")
}

// claimSocketPath binds path under its claim. Deciding a socket is stale,
// removing it and binding a new one are three steps, and two gateways
// starting together on a dead one's socket could interleave them: the second
// removed the socket the first had just bound, and both ended up listening,
// the first on a path nobody could reach. The claim makes the three steps
// one, and is held for as long as the listener is open.
func claimSocketPath(what, path, remedy string) (net.Listener, error) {
	if err := checkClaimableSocketPath(what, path, remedy); err != nil {
		return nil, err
	}
	lock, err := lockSocketClaim(path)
	if err != nil {
		return nil, err
	}
	if err := clearStaleUnixSocket(what, path, remedy); err != nil {
		unlockSocketClaim(lock)
		return nil, err
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		unlockSocketClaim(lock)
		return nil, fmt.Errorf("failed to listen on %s: %w", path, err)
	}
	return newClaimedListener(l.(*net.UnixListener), path, lock), nil
}

// lockSocketClaim takes an exclusive lock on <path>.claim, the socket's
// claim. It is LockFileEx on the file's first byte, without waiting, and
// the lock goes with the handle, so a gateway that was killed leaves
// nothing to clean up. The file itself is never removed: removing it would
// let a claimant lock a new file while another still holds the old one.
//
// The file is created in the socket's directory and takes its access
// list. A reparse point or anything else that is not a regular file is
// refused, so a planted link cannot aim the lock elsewhere.
func lockSocketClaim(path string) (*os.File, error) {
	lockPath := path + socketClaimSuffix
	f, err := openSocketClaim(lockPath)
	if err != nil {
		return nil, fmt.Errorf("cannot lock the gateway socket %s: %w\n"+
			"remove %s if no gateway is using it, or pick another socket path", path, err, lockPath)
	}
	var ol windows.Overlapped
	err = windows.LockFileEx(windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &ol)
	if err != nil {
		_ = f.Close()
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, fmt.Errorf("socket %s is in use by a running gateway", path)
		}
		return nil, fmt.Errorf("cannot lock the gateway socket %s: %w", path, err)
	}
	return f, nil
}

// openSocketClaim opens the claim file at lockPath, creating it when there
// is none, and refuses anything that is not a regular file.
func openSocketClaim(lockPath string) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(lockPath)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_ALWAYS,
		windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: lockPath, Err: err}
	}
	f := os.NewFile(uintptr(h), lockPath)
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, &fs.PathError{Op: "open", Path: lockPath, Err: errors.New("not a regular file")}
	}
	return f, nil
}

func unlockSocketClaim(f *os.File) {
	if f == nil {
		return
	}
	var ol windows.Overlapped
	_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &ol)
	_ = f.Close()
}

// claimOwnerOnlyUnixSocket claims path for the API socket, which publishes
// host ports and so must be reachable by its owner alone.
//
// Windows has no mode bits on a socket file, and a socket takes the access
// list of the directory it is created in. So the directory decides: it is
// made here with a protected list naming the process user, SYSTEM and
// Administrators, or, when it exists, checked to have exactly such a list.
// A directory that is neither is refused before anything is bound. The
// socket is then bound in it and inherits the list at creation. There is
// no bind first and restrict afterwards: connections made in between would
// be answered under the wider list.
func claimOwnerOnlyUnixSocket(path string) (net.Listener, error) {
	dir := filepath.Dir(path)
	if err := ownerOnlySocketDir(dir, "gateway API", "--api"); err != nil {
		return nil, err
	}
	return claimSocketPath("gateway API", path, "pass a shorter --api path")
}

// ownerOnlySocketDir makes dir, or verifies it, as the directory of a
// gateway socket. what names the socket and flag the option that set its
// path, for the message.
func ownerOnlySocketDir(dir, what, flag string) error {
	var err error
	if _, statErr := os.Stat(dir); errors.Is(statErr, fs.ErrNotExist) {
		err = store.MkdirOwnerOnly(dir)
	} else {
		err = store.VerifyOwnerOnly(dir)
	}
	if err != nil {
		return fmt.Errorf("the %s socket needs an owner-only directory on Windows, "+
			"and %s is not one: %w\n"+
			"pass a %s path in a directory that is missing, or that only this user, SYSTEM and Administrators can access",
			what, dir, err, flag)
	}
	return nil
}

// clearStaleUnixSocket reports whether path is free to bind, and removes
// the socket file when the last listener is gone.
//
// # Errors
//
// Returns an error when another process is listening, when the path holds
// something that is not a socket, and when the outcome cannot be classified.
func clearStaleUnixSocket(what, path, remedy string) error {
	if err := checkUnixSocketPathRemedy(what, path, remedy); err != nil {
		return err
	}
	info, statErr := os.Lstat(path)
	if errors.Is(statErr, fs.ErrNotExist) {
		return nil
	}
	if statErr != nil {
		return fmt.Errorf("cannot tell whether %s is a stale socket: %w", path, statErr)
	}
	if info.Mode().Type() != fs.ModeSocket {
		return notASocketError(what, path)
	}
	conn, err := net.DialTimeout("unix", path, time.Second)
	switch {
	case err == nil:
		_ = conn.Close()
		return fmt.Errorf("socket %s is in use by a running gateway", path)
	case errors.Is(err, windows.WSAECONNREFUSED):
		staleSocketFound(path)
		if rmErr := os.Remove(path); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) {
			return fmt.Errorf("failed to remove stale socket %s: %w", path, rmErr)
		}
		return nil
	default:
		return fmt.Errorf("cannot tell whether socket %s is in use: %w\n"+
			"refusing to remove it; if no gateway is running, remove the socket by hand", path, err)
	}
}

// prepareAPISocketDir makes or verifies the owner-only directory of the API
// socket before anything is bound, as the claim does later. Nothing is
// checked when the gateway serves no API socket.
func prepareAPISocketDir(apiPath string) error {
	if apiPath == "" {
		return nil
	}
	return ownerOnlySocketDir(filepath.Dir(apiPath), "gateway API", "--api")
}

// verifyGatewaySocket refuses a gateway socket that the user cannot tell is
// the user's own, before hull dials it or hands it to hvi. A gateway that
// another user had squatted would be handed the guest's frames.
//
// The directory must pass the owner-only check the gateway applies when it
// binds there. The owner of the socket file is checked as well, and a file
// owned by another user is refused. A socket file whose owner cannot be
// read is left to the directory check.
func verifyGatewaySocket(path string) error {
	dir := filepath.Dir(path)
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		return nil // no gateway is up; the dial says so
	}
	if err := store.VerifyOwnerOnly(dir); err != nil {
		return fmt.Errorf("refusing to join the gateway socket %s: its directory is not owner-only: %w", path, err)
	}
	if err := store.VerifyOwner(path); err != nil {
		if errors.Is(err, store.ErrForeignOwner) {
			return fmt.Errorf("refusing to join the gateway socket %s: %w", path, err)
		}
		log.WithError(err).Debugf("could not read the owner of %s; relying on its directory", path)
	}
	return nil
}
