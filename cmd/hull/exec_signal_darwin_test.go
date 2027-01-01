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

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/NOFireAI/urunit/go/agentproto"
	"github.com/urfave/cli/v3"
	"golang.org/x/sys/unix"

	"github.com/brig-sh/hull/pkg/store"
)

// TestExecSignalHelperProcess runs the real exec command in a process of its
// own, so that the signals and the exit status under test are a process's.
func TestExecSignalHelperProcess(t *testing.T) {
	if len(os.Args) < 5 || os.Args[2] != "--" || os.Args[3] != "hull-exec-signal-helper" {
		return
	}
	app := &cli.Command{
		Name:     "hull-test",
		Flags:    []cli.Flag{&cli.StringFlag{Name: "store-dir"}},
		Commands: []*cli.Command{execCommand()},
	}
	if err := app.Run(context.Background(), append([]string{"hull-test"}, os.Args[4:]...)); err != nil {
		fmt.Fprintf(os.Stderr, "hull-exec-error: %v\n", err)
		os.Exit(1)
	}
	os.Exit(0)
}

// execSession is a hull exec process attached to a fake guest agent.
type execSession struct {
	cmd    *exec.Cmd
	conn   net.Conn
	frames chan agentproto.Frame // from hull; closed when hull's end closes
	done   chan struct{}         // closed when hull has exited
	stderr bytes.Buffer          // read only after done
}

// execSetup is how a test starts hull exec.
type execSetup struct {
	stdin   *os.File
	tty     bool   // pass -t
	ctty    bool   // stdin is the controlling terminal of hull's new session
	ignored string // the signal hull starts with ignored: HUP, INT or none
	stalled bool   // the agent reads nothing after the open request
	vmm     int    // the pid recorded as the VMM's, the test's own by default
}

// startExecSession starts hull exec and returns once its command is open.
func startExecSession(t *testing.T, setup execSetup) *execSession {
	t.Helper()
	s, dir, _ := runCancellationStore(t)
	if _, err := s.CreateInstance("web"); err != nil {
		t.Fatal(err)
	}
	if setup.vmm == 0 {
		setup.vmm = os.Getpid()
	}
	// hull looks at this pid to see whether the instance is paused.
	if err := s.SaveInstance(&store.InstanceState{ID: "web", Status: "running", PID: setup.vmm, Backend: "hvi"}); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", s.InstanceAgentSocket("web"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	args := []string{exe, "-test.run=^TestExecSignalHelperProcess$", "--",
		"hull-exec-signal-helper", "--store-dir", dir, "exec"}
	if setup.tty {
		args = append(args, "-t")
	}
	args = append(args, "web", "true")
	if setup.ignored != "" {
		args = append([]string{"/bin/sh", "-c", "trap '' " + setup.ignored + `; exec "$0" "$@"`}, args...)
	}
	x := &execSession{
		cmd:    exec.Command(args[0], args[1:]...),
		frames: make(chan agentproto.Frame, 64),
		done:   make(chan struct{}),
	}
	x.cmd.Stdin, x.cmd.Stderr = setup.stdin, &x.stderr
	x.cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: setup.ctty}
	if err := x.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		_ = x.cmd.Wait()
		close(x.done)
	}()
	t.Cleanup(func() {
		select {
		case <-x.done:
		default:
			_ = x.cmd.Process.Kill()
			<-x.done
		}
	})

	if err := ln.(*net.UnixListener).SetDeadline(time.Now().Add(20 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if x.conn, err = ln.Accept(); err != nil {
		t.Fatalf("hull exec did not reach the agent: %v", err)
	}
	t.Cleanup(func() { _ = x.conn.Close() })
	go func() {
		defer close(x.frames)
		for {
			f, err := agentproto.ReadFrame(x.conn)
			if err != nil {
				return
			}
			x.frames <- f
			if setup.stalled {
				return
			}
		}
	}()
	x.waitFrame(t, agentproto.TypeOpen)
	return x
}

// waitFrame returns the next frame of the given type, skipping others.
func (x *execSession) waitFrame(t *testing.T, typ byte) agentproto.Frame {
	t.Helper()
	deadline := time.After(20 * time.Second)
	for {
		select {
		case f, ok := <-x.frames:
			if !ok {
				t.Fatalf("hull closed the connection before a frame of type %d", typ)
			}
			if f.Type == typ {
				return f
			}
		case <-deadline:
			t.Fatalf("no frame of type %d", typ)
		}
	}
}

func (x *execSession) waitSignal(t *testing.T, want syscall.Signal) {
	t.Helper()
	var got agentproto.Signal
	if err := json.Unmarshal(x.waitFrame(t, agentproto.TypeSignal).Payload, &got); err != nil {
		t.Fatal(err)
	}
	if syscall.Signal(got.Signal) != want {
		t.Fatalf("the agent got signal %d, want %d", got.Signal, want)
	}
}

// waitExit returns hull's wait status and what it wrote to stderr.
func (x *execSession) waitExit(t *testing.T) (syscall.WaitStatus, string) {
	t.Helper()
	select {
	case <-x.done:
	case <-time.After(20 * time.Second):
		t.Fatal("hull exec did not exit")
	}
	return x.cmd.ProcessState.Sys().(syscall.WaitStatus), x.stderr.String()
}

func (x *execSession) exitGuest(t *testing.T, code int) {
	t.Helper()
	if err := agentproto.WriteJSON(x.conn, agentproto.TypeExit, 1, agentproto.Exit{Code: code}); err != nil {
		t.Fatal(err)
	}
}

// waitRaw waits until the terminal is in raw mode.
func waitRaw(t *testing.T, tty *os.File) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if state, err := getTermios(int(tty.Fd())); err == nil && state.Lflag&syscall.ICANON == 0 {
			return
		}
	}
	t.Fatal("the terminal never became raw")
}

// A signal sent to hull exec -t reaches the command, hull exits with the
// command's status, and the terminal is as it was.
func TestExecForwardsSignalsFromATerminal(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGHUP, syscall.SIGTERM, syscall.SIGINT} {
		t.Run(sig.String(), func(t *testing.T) {
			_, slave := newPTY(t)
			before, err := getTermios(int(slave.Fd()))
			if err != nil {
				t.Fatal(err)
			}
			// Not hull's controlling terminal: that one is revoked when hull
			// exits, and its mode could not be read back.
			x := startExecSession(t, execSetup{stdin: slave, tty: true})
			waitRaw(t, slave)
			if err := x.cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			x.waitSignal(t, sig)

			// With the terminal still there, a command that takes its time
			// keeps hull waiting for longer than a closed one would.
			if sig == syscall.SIGHUP {
				select {
				case <-x.done:
					t.Fatal("hull did not wait for the command")
				case <-time.After(5 * time.Second):
				}
				// Nor does a second signal end hull once the first was sent.
				if err := x.cmd.Process.Signal(sig); err != nil {
					t.Fatal(err)
				}
				x.waitSignal(t, sig)
			}
			x.exitGuest(t, 43)
			if status, stderr := x.waitExit(t); !status.Exited() || status.ExitStatus() != 43 {
				t.Errorf("hull ended with %#x, want exit status 43; stderr %q", status, stderr)
			}
			after, err := getTermios(int(slave.Fd()))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before, after) {
				t.Errorf("terminal not restored:\nbefore %+v\nafter  %+v", before, after)
			}
		})
	}
}

func TestExecForwardsSignalsWithoutATerminal(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGHUP, syscall.SIGTERM, syscall.SIGINT} {
		t.Run(sig.String(), func(t *testing.T) {
			x := startExecSession(t, execSetup{})
			if err := x.cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			x.waitSignal(t, sig)
			x.exitGuest(t, 43)
			if status, stderr := x.waitExit(t); !status.Exited() || status.ExitStatus() != 43 {
				t.Errorf("hull ended with %#x, want exit status 43; stderr %q", status, stderr)
			}
		})
	}
}

// A signal that hull was started with ignored, as nohup does with SIGHUP and a
// shell with the SIGINT of a background job, neither ends hull nor reaches the
// command.
func TestExecKeepsAnInheritedIgnoredSignal(t *testing.T) {
	for name, sig := range map[string]syscall.Signal{"HUP": syscall.SIGHUP, "INT": syscall.SIGINT} {
		for _, tty := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s,tty=%t", name, tty), func(t *testing.T) {
				setup := execSetup{ignored: name}
				if tty {
					_, slave := newPTY(t)
					setup.stdin, setup.tty, setup.ctty = slave, true, true
				}
				x := startExecSession(t, setup)
				if tty {
					waitRaw(t, setup.stdin)
				}
				for _, s := range []syscall.Signal{sig, syscall.SIGTERM} {
					if err := x.cmd.Process.Signal(s); err != nil {
						t.Fatal(err)
					}
					// The two are not ordered when both are pending, so give a
					// wrongly caught one the time to go first.
					time.Sleep(200 * time.Millisecond)
				}
				x.waitSignal(t, syscall.SIGTERM)
				x.exitGuest(t, 0)
				x.waitExit(t)
			})
		}
	}
}

// fionread is FIONREAD of sys/filio.h, which x/sys does not have for darwin.
const fionread = 0x4004667f

// waitBlocked waits until hull can write nothing more to an agent that has
// stopped reading.
func (x *execSession) waitBlocked(t *testing.T) {
	t.Helper()
	raw, err := x.conn.(*net.UnixConn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	last, since := -1, time.Now()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		n := 0
		if err := raw.Control(func(fd uintptr) { n, err = unix.IoctlGetInt(int(fd), fionread) }); err != nil {
			t.Fatal(err)
		}
		if err != nil {
			t.Fatal(err)
		}
		if n != last {
			last, since = n, time.Now()
		}
		if n >= 4096 && time.Since(since) > 500*time.Millisecond {
			return
		}
	}
	t.Fatalf("hull's writes never blocked: %d bytes unread", last)
}

// waitKilledBy checks that hull ended by sig itself, as if uncaught.
func (x *execSession) waitKilledBy(t *testing.T, sig syscall.Signal) {
	t.Helper()
	if status, stderr := x.waitExit(t); !status.Signaled() || status.Signal() != sig {
		t.Errorf("hull ended with %#x, want death by %s; stderr %q", status, sig, stderr)
	}
}

// A signal that cannot be written to the guest, because the guest does not
// read what stdin filled the connection with, ends hull.
func TestExecDiesOfASignalItCannotSend(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGHUP, syscall.SIGTERM, syscall.SIGINT} {
		t.Run(sig.String(), func(t *testing.T) {
			zero, err := os.Open("/dev/zero")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = zero.Close() }()
			x := startExecSession(t, execSetup{stdin: zero, stalled: true})
			x.waitBlocked(t)
			if err := x.cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			x.waitKilledBy(t, sig)
		})
	}
}

// Dying of a signal leaves the terminal as it was too.
func TestExecRestoresTheTerminalWhenASignalEndsIt(t *testing.T) {
	master, slave := newPTY(t)
	before, err := getTermios(int(slave.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	x := startExecSession(t, execSetup{stdin: slave, tty: true, stalled: true})
	waitRaw(t, slave)
	go func() {
		// Type until hull takes no more; the end of the test closes master.
		for buf := make([]byte, 512); ; {
			if _, err := master.Write(buf); err != nil {
				return
			}
		}
	}()
	x.waitBlocked(t)
	if err := x.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	x.waitKilledBy(t, syscall.SIGHUP)
	after, err := getTermios(int(slave.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Errorf("terminal not restored:\nbefore %+v\nafter  %+v", before, after)
	}
}

// A paused guest reads nothing, though the connection still takes a signal.
func TestExecDiesOfASignalToAPausedGuest(t *testing.T) {
	vmm := exec.Command("/bin/sleep", "600")
	if err := vmm.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = vmm.Process.Kill()
		_ = vmm.Wait()
	})
	x := startExecSession(t, execSetup{vmm: vmm.Process.Pid, stalled: true})
	if err := vmm.Process.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if stopped, err := (darwinVMM{}).stopped(vmm.Process.Pid); err == nil && stopped {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the stand-in VMM did not stop")
		}
	}
	if err := x.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	x.waitKilledBy(t, syscall.SIGHUP)
}

// Two equal signals a millisecond apart do not end hull when the agent reads.
func TestExecSurvivesARepeatedSignal(t *testing.T) {
	for run := range 15 {
		x := startExecSession(t, execSetup{})
		for range 2 {
			if err := x.cmd.Process.Signal(syscall.SIGTERM); err != nil {
				t.Fatalf("run %d: %v", run, err)
			}
			time.Sleep(time.Millisecond)
		}
		x.waitSignal(t, syscall.SIGTERM)
		select {
		case <-x.done:
		case <-time.After(400 * time.Millisecond):
			x.exitGuest(t, 43)
		}
		if status, stderr := x.waitExit(t); !status.Exited() || status.ExitStatus() != 43 {
			t.Errorf("run %d: hull ended with %#x, want exit status 43; stderr %q", run, status, stderr)
		}
	}
}

// Nor do they when the look at the VMM or the write itself is slow. Both
// signals are sent, in order with one of another kind.
func TestRelaySignalsSendsARepeatedSignal(t *testing.T) {
	for name, delay := range map[string]struct{ stopped, send time.Duration }{
		"fast":      {},
		"slow ps":   {stopped: 300 * time.Millisecond},
		"slow send": {send: 20 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			for run := range 20 {
				sigs := make(chan os.Signal, 4)
				sent, ended := make(chan syscall.Signal, 4), make(chan syscall.Signal, 4)
				go relaySignals(sigs, time.Hour,
					func(sig syscall.Signal) error {
						time.Sleep(delay.send)
						sent <- sig
						return nil
					},
					func() bool {
						time.Sleep(delay.stopped)
						return false
					},
					func(sig syscall.Signal) { ended <- sig })
				want := []syscall.Signal{syscall.SIGTERM, syscall.SIGTERM, syscall.SIGHUP}
				for _, sig := range want {
					sigs <- sig
					time.Sleep(time.Millisecond)
				}
				for i, sig := range want {
					select {
					case got := <-sent:
						if got != sig {
							t.Fatalf("run %d: signal %d sent is %s, want %s", run, i, got, sig)
						}
					case sig := <-ended:
						t.Fatalf("run %d: ended by %s", run, sig)
					case <-time.After(20 * time.Second):
						t.Fatalf("run %d: signal %d was not sent", run, i)
					}
				}
				select {
				case sig := <-ended:
					t.Fatalf("run %d: ended by %s", run, sig)
				case <-time.After(300 * time.Millisecond):
				}
				close(sigs)
			}
		})
	}
}

// While a signal is unsent, the same one again ends hull after repeatGrace, and
// another kind does not. After it was sent, it can come again.
func TestRelaySignalsEndsOnASecondUnsentSignal(t *testing.T) {
	sigs := make(chan os.Signal) // unbuffered: a send returns once it is taken
	sending, release := make(chan syscall.Signal), make(chan struct{})
	ended := make(chan syscall.Signal, 1)
	go relaySignals(sigs, time.Hour,
		func(sig syscall.Signal) error {
			sending <- sig
			<-release
			return nil
		},
		func() bool { return false },
		func(sig syscall.Signal) { ended <- sig })

	for range 2 {
		sigs <- syscall.SIGHUP
		if got := <-sending; got != syscall.SIGHUP {
			t.Fatalf("sent %s, want SIGHUP", got)
		}
		release <- struct{}{}
		// The relay learns of the send a moment after it.
		time.Sleep(200 * time.Millisecond)
	}
	sigs <- syscall.SIGHUP
	<-sending
	sigs <- syscall.SIGTERM
	select {
	case sig := <-ended:
		t.Fatalf("ended by %s with one signal of each kind unsent", sig)
	case <-time.After(200 * time.Millisecond):
	}
	sigs <- syscall.SIGHUP
	select {
	case sig := <-ended:
		if sig != syscall.SIGHUP {
			t.Fatalf("ended by %s, want SIGHUP", sig)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("a second unsent SIGHUP did not end hull")
	}
}

// Closing the terminal ends hull even when the command ignores SIGHUP. The
// kernel sends the SIGHUP when the terminal is hull's controlling one, and
// hull sends its own when it is not. Either way the command gets one.
func TestExecEndsWhenTheTerminalCloses(t *testing.T) {
	for _, tty := range []bool{true, false} {
		for _, ctty := range []bool{true, false} {
			t.Run(fmt.Sprintf("tty=%t,ctty=%t", tty, ctty), func(t *testing.T) {
				master, slave := newPTY(t)
				x := startExecSession(t, execSetup{stdin: slave, tty: tty, ctty: ctty})
				if tty {
					waitRaw(t, slave)
				}
				if err := slave.Close(); err != nil {
					t.Fatal(err)
				}
				if err := master.Close(); err != nil {
					t.Fatal(err)
				}
				x.waitSignal(t, syscall.SIGHUP)
				status, stderr := x.waitExit(t)
				if !status.Exited() || status.ExitStatus() != 1 || !strings.Contains(stderr, "the terminal was closed") {
					t.Errorf("hull ended with %#x, want exit status 1; stderr %q", status, stderr)
				}
				for f := range x.frames {
					if f.Type == agentproto.TypeSignal {
						t.Errorf("the command got a second signal: %s", f.Payload)
					}
				}
			})
		}
	}
}

// A closed terminal does not cost a command that ends on SIGHUP its status.
func TestExecKeepsTheStatusOfACommandThatEndsOnHangup(t *testing.T) {
	master, slave := newPTY(t)
	x := startExecSession(t, execSetup{stdin: slave, tty: true, ctty: true})
	waitRaw(t, slave)
	_ = slave.Close()
	_ = master.Close()
	x.waitSignal(t, syscall.SIGHUP)
	x.exitGuest(t, 129)
	if status, stderr := x.waitExit(t); !status.Exited() || status.ExitStatus() != 129 {
		t.Errorf("hull ended with %#x, want exit status 129; stderr %q", status, stderr)
	}
}
