//go:build linux || darwin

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

package procinit

import (
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// waitForFile waits up to 10 s for path to exist.
func waitForFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s did not appear", path)
}

// waitTimeout waits up to d for cmd to finish and returns its status. It
// kills cmd and fails the test when d runs out.
func waitTimeout(t *testing.T, cmd *exec.Cmd, d time.Duration) int {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return exitCode(t, err)
	case <-time.After(d):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("init still running after %v", d)
		return -1
	}
}

// touch creates the empty file path.
func touch(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestInitExitStatus(t *testing.T) {
	cmd := initCommand(t, "--", "/bin/sh", "-c", "exit 7")
	if got := exitCode(t, cmd.Run()); got != 7 {
		t.Fatalf("status %d, want 7", got)
	}
}

func TestInitSignalledStatus(t *testing.T) {
	cmd := initCommand(t, "--", "/bin/sh", "-c", "kill -TERM $$")
	if got := exitCode(t, cmd.Run()); got != 128+int(syscall.SIGTERM) {
		t.Fatalf("status %d, want %d", got, 128+int(syscall.SIGTERM))
	}
}

func TestInitCommandNotFound(t *testing.T) {
	plain := filepath.Join(t.TempDir(), "plain")
	if err := os.WriteFile(plain, []byte("#!/bin/sh\nexit 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		cmd  string
		want int
	}{
		{name: "not on PATH", cmd: "hull-procinit-no-such-command", want: exitNotFound},
		{name: "no such path", cmd: "/nonexistent/hull-procinit", want: exitNotFound},
		{name: "not executable", cmd: plain, want: exitCannotExec},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := initCommand(t, "--", tc.cmd)
			if got := exitCode(t, cmd.Run()); got != tc.want {
				t.Fatalf("status %d, want %d", got, tc.want)
			}
		})
	}
}

// The signal goes to the init's pid only. The grandchild sees it because
// the init forwards it to the command's group. The command traps it with a
// no-op so it waits for the grandchild, and exits with the grandchild's 42.
func TestInitForwardsSignals(t *testing.T) {
	for _, tc := range []struct {
		name string
		sig  syscall.Signal
	}{
		{"TERM", syscall.SIGTERM},
		{"INT", syscall.SIGINT},
		{"HUP", syscall.SIGHUP},
		{"QUIT", syscall.SIGQUIT},
		{"USR1", syscall.SIGUSR1},
		{"USR2", syscall.SIGUSR2},
		{"WINCH", syscall.SIGWINCH},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			marker := filepath.Join(dir, "marker")
			ready := filepath.Join(dir, "ready")
			inner := `trap 'echo got > "$HULL_TEST_MARKER"; exit 42' ` + tc.name +
				`; echo up > "$HULL_TEST_READY"; while :; do sleep 0.02; done`
			outer := `trap : ` + tc.name + `; /bin/sh -c "$HULL_TEST_INNER"; exit $?`
			cmd := initCommand(t, "--", "/bin/sh", "-c", outer)
			cmd.Env = append(cmd.Env,
				"HULL_TEST_MARKER="+marker,
				"HULL_TEST_READY="+ready,
				"HULL_TEST_INNER="+inner)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			waitForFile(t, ready)
			if err := cmd.Process.Signal(tc.sig); err != nil {
				t.Fatal(err)
			}
			if got := waitTimeout(t, cmd, 10*time.Second); got != 42 {
				t.Fatalf("status %d, want 42", got)
			}
			if _, err := os.Stat(marker); err != nil {
				t.Fatalf("the grandchild did not trap SIG%s: %v", tc.name, err)
			}
		})
	}
}

func TestInitIdlesUntilTerm(t *testing.T) {
	cmd := initCommand(t)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		t.Fatalf("idle init exited early: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if got := exitCode(t, err); got != 0 {
			t.Fatalf("status %d, want 0", got)
		}
	case <-time.After(time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("idle init still running 1 s after SIGTERM")
	}
}

// The command exits 9 only when fd 3 is closed in it. A leaked fd 3 would
// also put "x" on the socket, which the first read would see.
func TestInitHoldFDNotInherited(t *testing.T) {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	peerFile := os.NewFile(uintptr(fds[0]), "peer")
	initEnd := os.NewFile(uintptr(fds[1]), "init-end")
	peer, err := net.FileConn(peerFile)
	_ = peerFile.Close()
	if err != nil {
		_ = initEnd.Close()
		t.Fatal(err)
	}
	defer func() { _ = peer.Close() }()

	release := filepath.Join(t.TempDir(), "release")
	script := `( echo x >&3 ) 2>/dev/null && exit 1
while [ ! -e "$HULL_TEST_RELEASE" ]; do sleep 0.02; done
exit 9`
	cmd := initCommand(t, "--hold-fd", "3", "--", "/bin/sh", "-c", script)
	cmd.Env = append(cmd.Env, "HULL_TEST_RELEASE="+release)
	cmd.ExtraFiles = []*os.File{initEnd}
	err = cmd.Start()
	_ = initEnd.Close()
	if err != nil {
		t.Fatal(err)
	}

	buf := make([]byte, 16)
	_ = peer.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	n, err := peer.Read(buf)
	var ne net.Error
	if !errors.As(err, &ne) || !ne.Timeout() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("read while the init runs = %q, %v, want a timeout", buf[:n], err)
	}

	touch(t, release)
	if got := waitTimeout(t, cmd, 10*time.Second); got != 9 {
		t.Fatalf("status %d, want 9 (1 means fd 3 reached the command)", got)
	}
	_ = peer.SetReadDeadline(time.Now().Add(5 * time.Second))
	if n, err := peer.Read(buf); !errors.Is(err, io.EOF) {
		t.Fatalf("read after the init exited = %q, %v, want EOF", buf[:n], err)
	}
}

// statusFIFO makes a FIFO for --status and opens its read end, and a write
// end of its own so a read waits for the init's line instead of seeing EOF.
// It returns the path and the read end.
func statusFIFO(t *testing.T) (string, *os.File) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "status")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	w, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = r.Close()
		_ = w.Close()
	})
	return path, r
}

// readStatus reads the init's status line from r. macOS does not poll a
// FIFO, so the read blocks in a goroutine of its own.
func readStatus(t *testing.T, r *os.File) string {
	t.Helper()
	if err := syscall.SetNonblock(int(r.Fd()), false); err != nil {
		t.Fatal(err)
	}
	type result struct {
		line string
		err  error
	}
	done := make(chan result, 1)
	go func() {
		var line []byte
		buf := make([]byte, 256)
		for {
			n, err := r.Read(buf)
			line = append(line, buf[:n]...)
			if i := strings.IndexByte(string(line), '\n'); i >= 0 {
				done <- result{line: string(line[:i])}
				return
			}
			if err != nil {
				done <- result{line: string(line), err: err}
				return
			}
		}
	}()
	select {
	case res := <-done:
		if res.err != nil {
			t.Fatalf("read the status: %q, %v", res.line, res.err)
		}
		return res.line
	case <-time.After(10 * time.Second):
		t.Fatal("the init wrote no status within 10 s")
		return ""
	}
}

// The init writes one status line: started once the command has been
// executed, or why it could not be, before it exits 126 or 127.
func TestInitReportsStatus(t *testing.T) {
	plain := filepath.Join(t.TempDir(), "plain")
	if err := os.WriteFile(plain, []byte("#!/bin/sh\nexit 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		cmd    []string
		status string
		exit   int
	}{
		{"started", []string{"/bin/sh", "-c", "exit 7"}, "started", 7},
		{"not on PATH", []string{"hull-procinit-no-such-command"},
			"failed hull-procinit-no-such-command: command not found", exitNotFound},
		{"no such path", []string{"/nonexistent/hull-procinit"},
			"failed fork/exec /nonexistent/hull-procinit: no such file or directory", exitNotFound},
		{"not executable", []string{plain}, "failed fork/exec " + plain + ": permission denied", exitCannotExec},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, r := statusFIFO(t)
			cmd := initCommand(t, append([]string{"--status", path, "--"}, tc.cmd...)...)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			if got := readStatus(t, r); got != tc.status {
				t.Errorf("status %q, want %q", got, tc.status)
			}
			if got := waitTimeout(t, cmd, 10*time.Second); got != tc.exit {
				t.Errorf("exit %d, want %d", got, tc.exit)
			}
		})
	}
}

// Without a command the init reports started as it begins to idle.
func TestInitReportsStatusIdle(t *testing.T) {
	path, r := statusFIFO(t)
	cmd := initCommand(t, "--status", path)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if got := readStatus(t, r); got != "started" {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("status %q, want started", got)
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	if got := waitTimeout(t, cmd, 10*time.Second); got != 0 {
		t.Fatalf("exit %d, want 0", got)
	}
}

// A FIFO no one reads means no one waits for the status: the init runs the
// command as it would without --status.
func TestInitStatusWithoutReader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := initCommand(t, "--status", path, "--", "/bin/sh", "-c", "exit 7")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if got := waitTimeout(t, cmd, 10*time.Second); got != 7 {
		t.Fatalf("exit %d, want 7", got)
	}
}
