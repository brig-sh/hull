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

//go:build darwin

package main

// A process instance never holds the user's terminal. Each process a run or
// an exec starts leads a session of its own, with no controlling terminal of
// the user's, and its streams reach the user's terminal through hull:
//
//   - When stdin and stdout are both terminals, hull makes a pseudo-terminal
//     for the process, which becomes its controlling terminal, puts the
//     user's terminal in raw mode, copies what the user types to it and what
//     it prints back through guestTerminalWriter, as a microVM's output goes,
//     and passes window size changes on. The process's group is the
//     pseudo-terminal's foreground group, so Ctrl-C and Ctrl-Z typed by the
//     user reach it there. hull never changes the foreground group of the
//     user's terminal, so the commands of a pipeline hull is part of keep it.
//   - Otherwise each stream that is a terminal goes through a pipe hull
//     copies, output through the same filter, and every other stream is
//     handed to the process as it is.
//
// When the process ends its session goes with it: the kernel revokes the
// pseudo-terminal from whatever the process left holding it, and hull stops
// copying, so nothing of the instance reads what the user types after.
//
// hull itself stays an ordinary job of the user's shell. Stopped with
// SIGTSTP it gives the terminal its modes back and stops; continued in the
// foreground it puts it in raw mode again. In the background it reads
// nothing and sets no modes until the shell brings it back: a read or a mode
// change from there stops it, as it stops any background job.

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// outputDrainWait bounds how long hull waits, once the process has ended and
// what it left has been stopped, for the copies of its output to finish. A
// process that cleared its environment and left its group may still hold a
// pipe hull copies from; its output is cut off there.
const outputDrainWait = 2 * time.Second

// processAttach is how the streams of a foreground run's or an exec's process
// reach hull's own: see the top of this file.
type processAttach struct {
	// userTerm is the user's terminal hull puts in raw mode, the stdin of a
	// pseudo-terminal session, and nil otherwise.
	userTerm *os.File
	saved    *syscall.Termios
	// master is the pseudo-terminal's master, or -1.
	master int
	// childFiles are the process's ends of the pseudo-terminal and pipes,
	// closed in hull once the process has started.
	childFiles []*os.File
	// outPipes are hull's read ends of the output pipes.
	outPipes []*os.File
	input    *inputRelay
	outputs  sync.WaitGroup
	starts   []func()
	stopSigs func()

	mu  sync.Mutex
	raw bool
}

// inputRelay copies a terminal stdin to the process, from started until
// finish.
type inputRelay struct {
	dst          io.WriteCloser
	stopR, stopW *os.File
	done         chan struct{}
	running      bool
}

// terminalFile returns s as a file when it is a terminal.
func terminalFile(s any) (*os.File, bool) {
	f, ok := s.(*os.File)
	if !ok || f == nil || !isTerminal(int(f.Fd())) {
		return nil, false
	}
	return f, true
}

// attachProcess sets c's streams and session for the given ones, as the top
// of this file says, and puts the user's terminal in raw mode for a
// pseudo-terminal session; in the background of a shell, that stops hull
// until the shell brings it to the foreground. The caller calls started once
// c has started, and finish once c has been waited for and what it left
// stopped, or once the start failed.
func attachProcess(c *exec.Cmd, in io.Reader, out, errOut io.Writer) (*processAttach, error) {
	a := &processAttach{master: -1}
	inF, inTerm := terminalFile(in)
	outF, outTerm := terminalFile(out)
	errF, errTerm := terminalFile(errOut)
	if inTerm && outTerm {
		if err := a.attachPTY(c, inF, outF, errOut, errTerm); err != nil {
			a.finish()
			return nil, err
		}
		return a, nil
	}
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	c.Stdin, c.Stdout, c.Stderr = in, out, errOut
	if inTerm {
		r, w, err := os.Pipe()
		if err != nil {
			a.finish()
			return nil, err
		}
		c.Stdin = r
		a.childFiles = append(a.childFiles, r)
		if err := a.relayInput(inF, w); err != nil {
			_ = w.Close()
			a.finish()
			return nil, err
		}
	}
	for _, o := range []struct {
		f    *os.File
		term bool
		dst  *io.Writer
	}{{outF, outTerm, &c.Stdout}, {errF, errTerm, &c.Stderr}} {
		if !o.term {
			continue
		}
		r, w, err := os.Pipe()
		if err != nil {
			a.finish()
			return nil, err
		}
		*o.dst = w
		a.childFiles = append(a.childFiles, w)
		a.outPipes = append(a.outPipes, r)
		sink := guestTerminalWriter(o.f)
		a.starts = append(a.starts, func() {
			a.outputs.Go(func() { _, _ = io.Copy(sink, r) })
		})
	}
	return a, nil
}

// attachPTY makes the pseudo-terminal session: the process's stdin, stdout
// and, when errOut is a terminal too, stderr are the pseudo-terminal, which is
// its controlling terminal.
func (a *processAttach) attachPTY(c *exec.Cmd, inF, outF *os.File, errOut io.Writer, errTerm bool) error {
	master, slave, err := openPTY()
	if err != nil {
		return err
	}
	a.master = master
	a.childFiles = append(a.childFiles, slave)
	// The pseudo-terminal starts with the user's modes, erase and interrupt
	// characters included, and the user's window size.
	if t, err := getTermios(int(inF.Fd())); err == nil {
		_ = setTermiosOn(int(slave.Fd()), t)
	}
	sizeFd := int(outF.Fd())
	setPTYSize(master, sizeFd)
	c.Stdin, c.Stdout, c.Stderr = slave, slave, errOut
	if errTerm {
		c.Stderr = slave
	}
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}

	a.userTerm = inF
	if err := a.makeRaw(); err != nil {
		return err
	}
	if err := a.relayInput(inF, masterWriter(master)); err != nil {
		return err
	}
	sink := guestTerminalWriter(outF)
	a.starts = append(a.starts, func() {
		a.outputs.Go(func() {
			buf := make([]byte, 32*1024)
			for {
				n, err := unix.Read(master, buf)
				if n > 0 {
					_, _ = sink.Write(buf[:n])
					continue
				}
				// The process's session ended: the kernel revoked the
				// terminal, and a read returns nothing more.
				if !errors.Is(err, unix.EINTR) {
					return
				}
			}
		})
	})

	follow, stopWinch := catchWindowSize(sizeFd)
	follow(func(uint16, uint16) { setPTYSize(master, sizeFd) })
	jobs := make(chan os.Signal, 2)
	signal.Notify(jobs, syscall.SIGTSTP, syscall.SIGCONT)
	jobsDone := make(chan struct{})
	go func() {
		defer close(jobsDone)
		for sig := range jobs {
			if sig == syscall.SIGTSTP {
				// The modes go back before hull stops, as a shell expects
				// of a job; a hull nobody can continue does not stop.
				a.restore()
				stopSelf()
			}
			if a.foreground() {
				_ = a.makeRaw()
				setPTYSize(master, sizeFd)
			}
		}
	}()
	a.stopSigs = func() {
		stopWinch()
		signal.Stop(jobs)
		close(jobs)
		<-jobsDone
	}
	return nil
}

// masterWriter writes to a pseudo-terminal's master, which finish closes.
type masterWriter int

func (m masterWriter) Write(p []byte) (int, error) {
	written := 0
	for written < len(p) {
		n, err := unix.Write(int(m), p[written:])
		if n > 0 {
			written += n
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return written, err
		}
	}
	return written, nil
}

func (masterWriter) Close() error { return nil }

// relayInput sets up the copy of src, a terminal, to dst, which runs from
// started until finish and then closes dst. It reads only when src has
// input, so it is not left in a read once finish ends it: what the user types
// after goes to whatever reads the terminal next. A read in the background
// stops hull, as it stops any job.
func (a *processAttach) relayInput(src *os.File, dst io.WriteCloser) error {
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	in := &inputRelay{dst: dst, stopR: r, stopW: w, done: make(chan struct{})}
	a.input = in
	a.starts = append(a.starts, func() {
		in.running = true
		go func() {
			defer close(in.done)
			defer func() { _ = dst.Close() }()
			copyWhileReadable(int(src.Fd()), int(r.Fd()), dst)
		}()
	})
	return nil
}

// copyWhileReadable copies from fd to dst until fd ends or fails, or stop
// becomes readable.
func copyWhileReadable(fd, stop int, dst io.Writer) {
	buf := make([]byte, 32*1024)
	for {
		var set unix.FdSet
		set.Set(fd)
		set.Set(stop)
		if _, err := unix.Select(max(fd, stop)+1, &set, nil, nil, nil); err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return
		}
		if set.IsSet(stop) {
			return
		}
		n, err := unix.Read(fd, buf)
		if n > 0 {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return
			}
			continue
		}
		if !errors.Is(err, unix.EINTR) && !errors.Is(err, unix.EAGAIN) {
			return
		}
	}
}

// started closes hull's copies of the process's ends and starts copying.
func (a *processAttach) started() {
	for _, f := range a.childFiles {
		_ = f.Close()
	}
	a.childFiles = nil
	for _, start := range a.starts {
		start()
	}
	a.starts = nil
}

// finish ends the session once the process has been waited for and what it
// left stopped, or undoes one whose process never started: it stops copying
// input, waits a while for the output copies to drain, gives the user's
// terminal its modes back and closes what is left.
func (a *processAttach) finish() {
	for _, f := range a.childFiles {
		_ = f.Close()
	}
	a.childFiles = nil
	if in := a.input; in != nil {
		_ = in.stopW.Close()
		if in.running {
			<-in.done
		} else {
			_ = in.dst.Close()
		}
		_ = in.stopR.Close()
		a.input = nil
	}
	drained := make(chan struct{})
	go func() {
		a.outputs.Wait()
		close(drained)
	}()
	select {
	case <-drained:
	case <-time.After(outputDrainWait):
		// A process hull could not find holds an output pipe: its output
		// is cut off here.
		for _, r := range a.outPipes {
			_ = r.SetReadDeadline(time.Now())
		}
		select {
		case <-drained:
		case <-time.After(time.Second):
		}
	}
	for _, r := range a.outPipes {
		_ = r.Close()
	}
	a.outPipes = nil
	if a.stopSigs != nil {
		a.stopSigs()
		a.stopSigs = nil
	}
	a.restore()
	if a.master >= 0 {
		_ = unix.Close(a.master)
		a.master = -1
	}
}

// makeRaw puts the user's terminal in raw mode, keeping the modes it had the
// first time.
func (a *processAttach) makeRaw() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.userTerm == nil || a.raw {
		return nil
	}
	// A change of modes from the background stops hull until the shell
	// continues it, and the call then fails with EINTR: it is made again,
	// in the foreground by then, or stopping hull once more.
	var orig *syscall.Termios
	var err error
	for {
		orig, err = makeRawTerminal(int(a.userTerm.Fd()))
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		return err
	}
	if a.saved == nil {
		a.saved = orig
	}
	a.raw = true
	return nil
}

// restore gives the user's terminal back the modes it had. hull may be in the
// background by then, after the shell continued it with bg, and a change of
// modes from there raises SIGTTOU, so the signal is ignored for the call.
func (a *processAttach) restore() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.userTerm == nil || !a.raw {
		return
	}
	signal.Ignore(syscall.SIGTTOU)
	_ = setTermiosOn(int(a.userTerm.Fd()), a.saved)
	signal.Reset(syscall.SIGTTOU)
	a.raw = false
}

// foreground reports whether hull's group holds the user's terminal in the
// foreground, or the terminal is not hull's controlling one, which no shell
// takes from it.
func (a *processAttach) foreground() bool {
	if a.userTerm == nil {
		return false
	}
	pgrp, err := unix.IoctlGetInt(int(a.userTerm.Fd()), unix.TIOCGPGRP)
	return err != nil || pgrp == unix.Getpgrp()
}

// stopSelf stops hull as a job stops, so the shell that started it sees it
// stop, and returns once the shell has continued it. The kernel discards the
// stop signals of a terminal in an orphaned group, which no shell would
// continue, so hull stops itself only while its parent is a shell's: in its
// session, in another group. SIGSTOP, since hull catches SIGTSTP.
func stopSelf() {
	ppid := os.Getppid()
	if ppid <= 1 {
		return
	}
	ppgrp, err := unix.Getpgid(ppid)
	if err != nil || ppgrp == unix.Getpgrp() {
		return
	}
	psid, err := unix.Getsid(ppid)
	if err != nil {
		return
	}
	if sid, err := unix.Getsid(0); err != nil || sid != psid {
		return
	}
	_ = unix.Kill(os.Getpid(), unix.SIGSTOP)
}

// openPTY opens a pseudo-terminal pair: the master, as a descriptor, and the
// slave, which does not become hull's controlling terminal.
func openPTY() (int, *os.File, error) {
	master, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, nil, err
	}
	var name [128]byte
	for _, req := range []struct {
		op  uint
		arg uintptr
	}{{unix.TIOCPTYGRANT, 0}, {unix.TIOCPTYUNLK, 0}, {unix.TIOCPTYGNAME, uintptr(unsafe.Pointer(&name[0]))}} {
		if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(master), uintptr(req.op), req.arg); errno != 0 {
			_ = unix.Close(master)
			return -1, nil, errno
		}
	}
	n := bytes.IndexByte(name[:], 0)
	if n < 0 {
		n = len(name)
	}
	slave, err := os.OpenFile(string(name[:n]), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		_ = unix.Close(master)
		return -1, nil, err
	}
	return master, slave, nil
}

// setPTYSize gives the pseudo-terminal master holds the window size of the
// terminal sizeFd; the kernel sends SIGWINCH to its foreground group.
func setPTYSize(master, sizeFd int) {
	rows, cols := terminalSize(sizeFd)
	_ = unix.IoctlSetWinsize(master, unix.TIOCSWINSZ, &unix.Winsize{Row: rows, Col: cols})
}

// setTermiosOn applies t to the terminal fd.
func setTermiosOn(fd int, t *syscall.Termios) error {
	if t == nil {
		return nil
	}
	if _, _, errno := syscall.Syscall6(syscall.SYS_IOCTL, uintptr(fd), uintptr(syscall.TIOCSETA),
		uintptr(unsafe.Pointer(t)), 0, 0, 0); errno != 0 {
		return errno
	}
	return nil
}
