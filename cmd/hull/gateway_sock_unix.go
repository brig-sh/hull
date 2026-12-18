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

//go:build darwin || linux

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// claimUnixSocket listens on path, refusing to steal it from a live process.
// Three dial outcomes are conclusive, and only these three:
//
//	nil            something answered, so another gateway owns the path
//	ECONNREFUSED   the socket file outlived its listener, so it is stale
//	ENOENT         nothing is at the path, so there is nothing to remove
//
// Every other outcome means only that we could not reach the socket, which
// is not the same as proof that nobody is listening — EACCES because a
// directory on the way is not searchable, or because the socket's own mode
// was changed; ENOTSOCK because something that is not a socket sits at the
// path; a dial that times out. A live gateway we cannot dial looks exactly
// like a stale file, so an outcome we cannot classify refuses instead of
// removing. Refusing is recoverable and says why; unlinking the socket a
// running gateway is serving is not, and it detaches that gateway from its
// own address while it keeps running.
//
// The honest limit of dialling: on BSD a full accept queue also refuses, so
// a wedged-but-live gateway can still read as stale. Narrowing "unreachable"
// to "refused" does not make dialling a sound liveness test.
func claimUnixSocket(path string) (net.Listener, error) {
	// Deciding a socket is stale, removing it and binding a new one are three
	// steps, and two gateways starting together on a crashed one's socket
	// could interleave them: the second removed the socket the first had just
	// bound, and both ended up listening, the first on a path nobody could
	// reach. The claim lock makes the three steps one, and is held for as long
	// as the listener is open.
	const remedy = "move the store to a shorter path (--store-dir) or use a shorter instance name"
	if err := checkClaimableSocketPath("gateway", path, remedy); err != nil {
		return nil, err
	}
	lock, err := lockSocketClaim(path)
	if err != nil {
		return nil, err
	}
	if err := clearStaleUnixSocket("gateway", path, remedy); err != nil {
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

// lockSocketClaim takes an exclusive lock on a file beside path, the socket's
// claim. The lock goes with the process, so a crashed gateway leaves nothing
// to clean up, and the file itself is never removed: removing it would let a
// claimant lock a new file while another still holds the old one.
func lockSocketClaim(path string) (*os.File, error) {
	lockPath := path + socketClaimSuffix
	f, err := openSocketClaim(lockPath)
	if err != nil {
		return nil, fmt.Errorf("cannot lock the gateway socket %s: %w\n"+
			"remove %s if no gateway is using it, or pick another socket path", path, bareErr(err), lockPath)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, fmt.Errorf("socket %s is in use by a running gateway", path)
		}
		return nil, fmt.Errorf("cannot lock the gateway socket %s: %w", path, err)
	}
	return f, nil
}

// openSocketClaim opens the claim file at lockPath, creating it 0600 when
// there is none. The mode is set after the create, so the umask does not
// change it.
//
// The file is the owner's alone. Anyone who can open it can flock it, and a
// claim file another user can hold is a socket path they can keep every
// gateway of yours off. One left by another user in a shared directory such
// as /tmp cannot be opened, and the error names it. So one socket path in a
// shared sticky directory, used by gateways of several users, is not
// supported: the first user's claim file keeps the others off it.
//
// An existing file is opened without O_CREAT. Linux's protected_regular
// refuses an O_CREAT open of a file another user owns in a sticky directory,
// even one that only opens it. It is opened read-write because flock on NFS
// is an fcntl lock, and an exclusive one needs a writable descriptor.
// O_NOFOLLOW keeps a planted symlink from aiming the lock elsewhere, and
// O_NONBLOCK keeps a planted FIFO from blocking the open; anything but a
// regular file is refused.
func openSocketClaim(lockPath string) (*os.File, error) {
	const flags = unix.O_RDWR | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC
	for range 3 {
		fd, err := unix.Open(lockPath, flags, 0)
		if errors.Is(err, unix.ENOENT) {
			fd, err = unix.Open(lockPath, flags|unix.O_CREAT|unix.O_EXCL, 0o600)
			if errors.Is(err, unix.EEXIST) {
				continue // another claimant created it first; open theirs
			}
			if err == nil {
				if err = unix.Fchmod(fd, 0o600); err != nil {
					_ = unix.Close(fd)
				}
			}
		}
		if err != nil {
			return nil, &fs.PathError{Op: "open", Path: lockPath, Err: err}
		}
		f := os.NewFile(uintptr(fd), lockPath)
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
	return nil, &fs.PathError{Op: "open", Path: lockPath, Err: unix.EEXIST}
}

func unlockSocketClaim(f *os.File) {
	if f == nil {
		return
	}
	_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
	_ = f.Close()
}

// claimOwnerOnlyUnixSocket claims path the way claimUnixSocket does, and
// leaves it readable and writable by its owner alone.
//
// Only the API socket takes this. It publishes host ports, so its mode is the
// gate on who may, and net.Listen leaves whatever the umask leaves -- under
// umask 000, any user on the machine. The control and QEMU sockets are what a
// member connects to, and what may reach those is not this function's to
// narrow.
//
// The socket is bound in a directory of this gateway's own, given its mode
// there, and hard-linked to path. Listening on path and chmodding after would
// leave a window where the socket answers at the name callers use with the
// mode the umask left.
//
// A crash between making that directory and removing it leaves one behind,
// three syscalls wide. Nothing sweeps it: a sweep would have to tell debris
// from the staging directory of a gateway claiming a path right now, and
// removing one of those breaks a claim that was going to succeed.
//
// Two things the staging name has to be, both learned by getting them wrong.
// It is a fresh directory rather than a name beside path, because a name
// derived from path can be a socket another gateway is serving, and claiming
// it would unlink a live one. And it is linked rather than renamed, because
// rename replaces whatever it lands on: a gateway that bound path while this
// one was staging would be silently displaced, where a plain Listen would
// have refused. link fails with EEXIST instead, so that gateway keeps it.
//
// # Errors
//
// Returns an error when another process holds path, when path or the staged
// name is too long for a socket, or when the socket cannot be bound,
// restricted or linked.
func claimOwnerOnlyUnixSocket(path string) (l net.Listener, err error) {
	// The same claim lock as claimUnixSocket: clearing a stale socket and
	// linking the new one are separate steps too.
	const remedy = "pass a shorter --api path"
	if err := checkClaimableSocketPath("gateway API", path, remedy); err != nil {
		return nil, err
	}
	// Beside path rather than in TMPDIR: link works within one filesystem.
	parent := filepath.Dir(path)
	if err := checkStagedSocketPath(path, parent); err != nil {
		return nil, err
	}
	lock, err := lockSocketClaim(path)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			unlockSocketClaim(lock)
		}
	}()
	if err := clearStaleUnixSocket("gateway API", path, remedy); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(parent, stagingPrefix)
	if err != nil {
		// The directory, not the name inside it that MkdirTemp invented and
		// the caller cannot act on.
		return nil, fmt.Errorf("cannot stage the gateway API socket in %s: %w\n"+
			"pass an --api path in a directory this user can write", parent, bareErr(err))
	}
	defer func() { _ = os.RemoveAll(dir) }()

	staging := filepath.Join(dir, stagedSocketName)
	l, err = net.Listen("unix", staging)
	if err != nil {
		return nil, fmt.Errorf("failed to listen on %s: %w", path, err)
	}
	if err := os.Chmod(staging, 0o600); err != nil {
		_ = l.Close()
		return nil, fmt.Errorf("failed to restrict %s: %w", path, err)
	}
	if err := os.Link(staging, path); err != nil {
		_ = l.Close()
		return nil, fmt.Errorf("failed to name %s: %w", path, err)
	}
	return newClaimedListener(l.(*net.UnixListener), path, lock), nil
}

// stagingPrefix names the directory the API socket is bound in before it is
// linked to the path a caller gave.
const stagingPrefix = ".hull-api"

// stagedSocketName is the socket's name inside that directory.
const stagedSocketName = "s"

// stagedSocketOverhead is what staging adds to a socket's directory: the
// prefix, the ten digits MkdirTemp appends, the socket's own name and the two
// separators.
const stagedSocketOverhead = len(stagingPrefix) + 10 + len(stagedSocketName) + 2

// checkStagedSocketPath rejects an API socket path whose directory leaves no
// room to stage it.
//
// The refusal names the path the caller gave and the length staging needs.
// Naming the staged path instead reports a directory this gateway invented
// and has already removed, and a byte count for a string the caller never
// typed.
//
// # Errors
//
// Returns an error when the staged path would exceed what the kernel binds.
func checkStagedSocketPath(path, parent string) error {
	staged := len(parent) + stagedSocketOverhead
	if staged <= unixSocketPathMax {
		return nil
	}
	return fmt.Errorf("gateway API socket path is %d bytes and staging it needs %d, "+
		"over the %d a unix socket takes on this OS: %s\n"+
		"pass an --api path in a shorter directory",
		len(path), staged, unixSocketPathMax, path)
}

// bareErr strips the path a syscall wrapper repeats back, leaving the reason.
// The paths in this file are ones the caller did not choose, so repeating
// them buries the part they can act on.
func bareErr(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

// clearStaleUnixSocket reports whether path is free to bind, and removes the
// socket file when the last listener is gone.
//
// # Errors
//
// Returns an error when another process is listening, and when the outcome
// cannot be classified.
func clearStaleUnixSocket(what, path, remedy string) error {
	if err := checkUnixSocketPathRemedy(what, path, remedy); err != nil {
		return err
	}
	conn, err := net.DialTimeout("unix", path, time.Second)
	switch {
	case err == nil:
		_ = conn.Close()
		return fmt.Errorf("socket %s is in use by a running gateway", path)
	case errors.Is(err, syscall.ECONNREFUSED):
		// Nobody is listening: the file the last gateway left behind is
		// ours to clear. Linux refuses a connection to a path that holds
		// a file other than a socket with ECONNREFUSED too, so only a
		// socket is removed: the path may be a file of the user's.
		staleSocketFound(path)
		info, statErr := os.Lstat(path)
		if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
			return fmt.Errorf("cannot tell whether %s is a stale socket: %w", path, statErr)
		}
		if statErr == nil && info.Mode().Type() != fs.ModeSocket {
			return notASocketError(what, path)
		}
		rmErr := os.Remove(path)
		if rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) {
			return fmt.Errorf("failed to remove stale socket %s: %w", path, rmErr)
		}
	case errors.Is(err, fs.ErrNotExist):
		// Nothing at the path. net.Listen creates it.
	default:
		return fmt.Errorf("cannot tell whether socket %s is in use: %w\n"+
			"refusing to remove it; if no gateway is running, remove the socket by hand", path, err)
	}
	return nil
}

// prepareAPISocketDir checks, before anything is bound, that the API socket
// can be given its owner-only mode. On unix the mode is set on the socket
// itself, so there is nothing to prepare.
func prepareAPISocketDir(string) error { return nil }
