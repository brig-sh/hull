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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/NOFireAI/urunit/go/agentproto"
	"github.com/urfave/cli/v3"
)

// execUserUsage is the help of exec's --user. macOS hull hands the user to
// the guest's agent as given, and the agent looks a name up in the guest's
// /etc/passwd, so a name works here, unlike on Linux.
const execUserUsage = "run as this guest user (name, uid, or uid:gid); default: the image's configured user"

// bundleUser reads the uid:gid the image was configured with from the
// instance's OCI bundle. Empty (root) stays empty so the agent treats it
// as the default identity.
func bundleUser(bundleDir string) string {
	data, err := os.ReadFile(filepath.Join(bundleDir, "config.json"))
	if err != nil {
		return ""
	}
	var spec struct {
		Process struct {
			User struct {
				UID uint32 `json:"uid"`
				GID uint32 `json:"gid"`
			} `json:"user"`
		} `json:"process"`
	}
	if err := json.Unmarshal(data, &spec); err != nil {
		return ""
	}
	if spec.Process.User.UID == 0 && spec.Process.User.GID == 0 {
		return ""
	}
	return fmt.Sprintf("%d:%d", spec.Process.User.UID, spec.Process.User.GID)
}

const (
	// hangupPoll is how often a session looks whether its terminal is gone.
	hangupPoll = time.Second
	// hangupSettle is how long the kernel's SIGHUP may take to follow.
	hangupSettle = 500 * time.Millisecond
	// hangupGrace is how long the command has to end after the SIGHUP of a
	// terminal that closed. urunc gives it the same on Linux.
	hangupGrace = 2 * time.Second
)

// execTTYSignals is capabilities.exec.ttySignals: execInstance passes the
// signals on under a terminal too. The tests in exec_signal_darwin_test.go
// hold it to that.
const execTTYSignals = true

func execInstance(_ context.Context, cmd *cli.Command) error {
	instanceID, argv, err := execArgs(cmd)
	if err != nil {
		return err
	}

	s, err := globalStore(cmd)
	if err != nil {
		return err
	}
	state, err := s.GetInstance(instanceID)
	if err != nil {
		return instanceReadError(instanceID, err)
	}
	if state.Status != "running" {
		return fmt.Errorf("instance %s is not running (status: %s)", instanceID, state.Status)
	}
	if err := requireNotPaused(hostVMM, state); err != nil {
		return err
	}

	sockPath := s.InstanceAgentSocket(instanceID)
	conn, err := net.Dial("unix", sockPath)
	if err != nil {
		return fmt.Errorf("cannot reach guest agent at %s (instance started without agent transport, or image lacks /urunit-agent): %w", sockPath, err)
	}
	defer func() { _ = conn.Close() }()
	// The dial reaches the VMM, which accepts before the guest agent
	// listens. Without a ping, a session opened then waits forever.
	if err := pingAgent(conn, execHandshakeTimeout); err != nil {
		return fmt.Errorf("guest agent at %s is not answering (it may still be starting): %w", sockPath, err)
	}

	// While this exec session is attached, sample the VM it belongs to.
	// This is how a detached VM (a wrapped agent sandbox) reports metrics:
	// only while a session is actually using it. The per-instance flock
	// in the sampler keeps concurrent sessions from double-counting.
	stopMetrics := startVMMMetricsSampler(state.PID, state.Backend, vcpusFromCmdLine(state.CmdLine),
		state.StartTime, s.InstanceDir(instanceID))
	defer stopMetrics()

	stdinFd := int(os.Stdin.Fd())
	stdinIsTTY := isTerminal(stdinFd)

	opts, err := newExecOptions(cmd, int(os.Stdout.Fd()), int(os.Stdin.Fd()), int(os.Stderr.Fd()))
	if err != nil {
		return err
	}
	useTTY := opts.tty

	// All frames of this exec ride stream 1: one CLI process, one session.
	const stream = 1
	var wmu sync.Mutex
	writeFrame := func(typ byte, payload []byte) error {
		wmu.Lock()
		defer wmu.Unlock()
		return agentproto.WriteFrame(conn, typ, stream, payload)
	}
	writeJSON := func(typ byte, v any) error {
		wmu.Lock()
		defer wmu.Unlock()
		return agentproto.WriteJSON(conn, typ, stream, v)
	}

	// Like docker exec, default to the identity the image was configured
	// with; --user overrides, and --user root gets the old behavior.
	userSpec := cmd.String("user")
	if userSpec == "" {
		userSpec = bundleUser(state.BundleDir)
	}

	req := agentproto.OpenRequest{
		Argv: argv,
		Env:  opts.env,
		Cwd:  cmd.String("cwd"),
		User: userSpec,
		TTY:  useTTY,
		Rows: opts.rows,
		Cols: opts.cols,
	}
	// Signals that would end hull go to the command instead, and hull then
	// exits with the command's status; relaySignals says when one ends hull
	// after all. That includes a SIGINT under -t with a terminal on stdin: raw
	// mode turns ^C into a byte, so one that arrives was sent by a process,
	// and dying of it would leave the terminal raw. They are caught from
	// before the command can start, so none is lost while it does.
	//
	// A SIGHUP or SIGINT that hull was started with ignored is not meant for
	// the command either: nohup ignores SIGHUP, and a shell ignores SIGINT for
	// a background job. Go catches an ignored SIGTERM regardless and cannot
	// tell that it was ignored, so SIGTERM is always caught, as on Linux.
	sigs := make(chan os.Signal, 4)
	hupIgnored, intIgnored := signal.Ignored(syscall.SIGHUP), signal.Ignored(syscall.SIGINT)
	signal.Notify(sigs, syscall.SIGTERM)
	if !hupIgnored {
		signal.Notify(sigs, syscall.SIGHUP)
	}
	if !intIgnored {
		signal.Notify(sigs, syscall.SIGINT)
	}
	defer signal.Stop(sigs)

	// lastHUP is when a SIGHUP last went to the command, in Unix nanoseconds.
	var lastHUP atomic.Int64
	forward := func(sig syscall.Signal) error {
		if sig == syscall.SIGHUP {
			lastHUP.Store(time.Now().UnixNano())
		}
		return writeJSON(agentproto.TypeSignal, agentproto.Signal{Signal: int(sig)})
	}
	// opened is closed once the command is open and the terminal is raw: the
	// agent drops a signal for a session it does not know. The relay runs
	// before that, since the open request can block as well.
	opened := make(chan struct{})
	// termMu keeps the terminal from going raw while a signal ends hull, and
	// guards origTermios until opened is closed.
	var termMu sync.Mutex
	var origTermios *syscall.Termios
	go relaySignals(sigs, signalBound,
		func(sig syscall.Signal) error {
			<-opened
			return forward(sig)
		},
		func() bool {
			stopped, err := hostVMM.stopped(state.PID)
			return err == nil && stopped
		},
		func(sig syscall.Signal) {
			termMu.Lock() // for good: hull ends here
			restoreTerminal(origTermios)
			dieBySignal(sig)
		})

	if err := writeJSON(agentproto.TypeOpen, req); err != nil {
		return fmt.Errorf("send open request: %w", err)
	}

	// Raw mode is stdin's business: it is the descriptor whose echo and line
	// discipline we take over.
	if useTTY && stdinIsTTY {
		termMu.Lock()
		origTermios, err = makeRawTerminal(stdinFd)
		termMu.Unlock()
		if err != nil {
			return fmt.Errorf("set raw mode: %w", err)
		}
		defer restoreTerminal(origTermios)
	}

	close(opened)

	// A command that ignores SIGHUP must not keep hull, and itself, running
	// behind a terminal that was closed. Closing the connection makes the
	// agent kill the command.
	var hungUp atomic.Bool
	if stdinIsTTY && !hupIgnored {
		go func() {
			var alive int64 // when the terminal was last seen open
			for now := time.Now(); !terminalHungUp(stdinFd); now = time.Now() {
				alive = now.UnixNano()
				time.Sleep(hangupPoll)
			}
			// The kernel signals only the processes the terminal controls,
			// so the command may not have had its SIGHUP. Give the kernel's
			// time to arrive, so as not to send a second one. The write can
			// block on a guest that reads nothing, and must not hold up the
			// end.
			time.Sleep(hangupSettle)
			if lastHUP.Load() <= alive {
				go func() { _ = forward(syscall.SIGHUP) }()
			}
			time.Sleep(hangupGrace)
			hungUp.Store(true)
			_ = conn.Close()
		}()
	}

	// Following resizes is a question about the descriptor we measured, not
	// about stdin: `exec -t web top </dev/null` measures stdout and would
	// otherwise start at the right geometry and then never follow the window.
	// SIGWINCH reaches us either way, since it is delivered to the foreground
	// process group of the controlling terminal rather than through a
	// descriptor.
	if useTTY && opts.sizeFdIsTerminal {
		follow, stop := catchWindowSize(opts.sizeFd)
		defer stop()
		follow(func(rows, cols uint16) {
			_ = writeJSON(agentproto.TypeResize, agentproto.Resize{Rows: rows, Cols: cols})
		})
	}

	// stdin pump.
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, rerr := os.Stdin.Read(buf)
			if n > 0 {
				if werr := writeFrame(agentproto.TypeStdin, buf[:n]); werr != nil {
					return
				}
			}
			if rerr != nil {
				_ = writeFrame(agentproto.TypeCloseStdin, nil)
				return
			}
		}
	}()

	// Guest bytes reaching an interactive terminal go through the filter --
	// see guestTerminalWriter for what it neutralises and why. Each stream
	// gets its own filter: they carry independent escape state.
	guestOut := guestTerminalWriter(os.Stdout)
	guestErr := guestTerminalWriter(os.Stderr)

	// Frame loop: relay output until the session exits.
	for {
		f, rerr := agentproto.ReadFrame(conn)
		if rerr != nil {
			restoreTerminal(origTermios)
			if hungUp.Load() {
				return errors.New("the terminal was closed and the command did not end on SIGHUP: hull ended the session")
			}
			return fmt.Errorf("connection to guest agent lost: %w", rerr)
		}
		if f.Stream != stream {
			continue
		}
		switch f.Type {
		case agentproto.TypeStdout:
			_, _ = guestOut.Write(f.Payload)
		case agentproto.TypeStderr:
			_, _ = guestErr.Write(f.Payload)
		case agentproto.TypeExit:
			var ex agentproto.Exit
			_ = json.Unmarshal(f.Payload, &ex)
			restoreTerminal(origTermios)
			// This os.Exit propagates the guest exit code and skips the
			// funnels in main; the command itself succeeded, so report
			// it here. A nonzero guest exit is not an urunc error.
			sendCommandEvent("ok", "")
			os.Exit(ex.Code)
		case agentproto.TypeError:
			var ae agentproto.Error
			_ = json.Unmarshal(f.Payload, &ae)
			restoreTerminal(origTermios)
			// The message is entirely the guest's, and the error it goes
			// into is printed by fatal(), which filters nothing.
			return fmt.Errorf("guest agent: %s", sanitizeGuestText(ae.Message))
		}
	}
}

// sanitizeGuestError makes an error safe to print when its message may carry
// guest-chosen bytes.
//
// Wrapping rather than reformatting keeps errors.Is and errors.As working for
// callers that check the class, while what reaches the terminal is filtered.
func sanitizeGuestError(err error) error {
	if err == nil {
		return nil
	}
	return sanitizedError{err}
}

type sanitizedError struct{ err error }

func (e sanitizedError) Error() string { return sanitizeGuestText(e.err.Error()) }
func (e sanitizedError) Unwrap() error { return e.err }
