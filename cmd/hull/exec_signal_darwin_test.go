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

// startExecSession starts hull exec and returns once its command is open.
// With ctty, stdin is the controlling terminal of hull's new session.
func startExecSession(t *testing.T, stdin *os.File, tty, ctty, ignoreHUP bool) *execSession {
	t.Helper()
	s, dir, _ := runCancellationStore(t)
	if _, err := s.CreateInstance("web"); err != nil {
		t.Fatal(err)
	}
	// hull looks at this pid to see whether the instance is paused.
	if err := s.SaveInstance(&store.InstanceState{ID: "web", Status: "running", PID: os.Getpid(), Backend: "hvi"}); err != nil {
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
	if tty {
		args = append(args, "-t")
	}
	args = append(args, "web", "true")
	if ignoreHUP {
		args = append([]string{"/bin/sh", "-c", `trap '' HUP; exec "$0" "$@"`}, args...)
	}
	x := &execSession{
		cmd:    exec.Command(args[0], args[1:]...),
		frames: make(chan agentproto.Frame, 64),
		done:   make(chan struct{}),
	}
	x.cmd.Stdin, x.cmd.Stderr = stdin, &x.stderr
	x.cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: ctty}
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
			x := startExecSession(t, slave, true, false, false)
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
			x := startExecSession(t, nil, false, false, false)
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

// Under nohup, a SIGHUP neither ends hull nor reaches the command.
func TestExecKeepsAnInheritedIgnoredSIGHUP(t *testing.T) {
	_, slave := newPTY(t)
	x := startExecSession(t, slave, true, true, true)
	waitRaw(t, slave)
	for _, sig := range []syscall.Signal{syscall.SIGHUP, syscall.SIGTERM} {
		if err := x.cmd.Process.Signal(sig); err != nil {
			t.Fatal(err)
		}
		// The two are not ordered when both are pending, so give a wrongly
		// caught SIGHUP the time to go first.
		time.Sleep(200 * time.Millisecond)
	}
	x.waitSignal(t, syscall.SIGTERM)
	x.exitGuest(t, 0)
	x.waitExit(t)
}

// Closing the terminal ends hull even when the command ignores SIGHUP. The
// kernel sends the SIGHUP when the terminal is hull's controlling one, and
// hull sends its own when it is not. Either way the command gets one.
func TestExecEndsWhenTheTerminalCloses(t *testing.T) {
	for _, tty := range []bool{true, false} {
		for _, ctty := range []bool{true, false} {
			t.Run(fmt.Sprintf("tty=%t,ctty=%t", tty, ctty), func(t *testing.T) {
				master, slave := newPTY(t)
				x := startExecSession(t, slave, tty, ctty, false)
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
	x := startExecSession(t, slave, true, true, false)
	waitRaw(t, slave)
	_ = slave.Close()
	_ = master.Close()
	x.waitSignal(t, syscall.SIGHUP)
	x.exitGuest(t, 129)
	if status, stderr := x.waitExit(t); !status.Exited() || status.ExitStatus() != 129 {
		t.Errorf("hull ended with %#x, want exit status 129; stderr %q", status, stderr)
	}
}
