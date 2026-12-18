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

//go:build linux || darwin

package procinit

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// helperFlag, as this test binary's first argument, makes it one of the
// helpers below instead of the tests.
const helperFlag = "-procinit-helper="

func init() {
	if len(os.Args) < 2 || !strings.HasPrefix(os.Args[1], helperFlag) {
		return
	}
	switch strings.TrimPrefix(os.Args[1], helperFlag) {
	case "steal":
		os.Exit(stealThenRead())
	case "read":
		os.Exit(readLine())
	case "leader":
		os.Exit(leadBackgroundInit())
	case "noop":
		os.Exit(0)
	}
	os.Exit(99)
}

// stealThenRead runs a child that makes its own group the terminal's
// foreground and exits without handing it back, as a shell's job can, and
// then reads a line from the terminal, which stops it with SIGTTIN.
func stealThenRead() int {
	if p := os.Getenv("HULL_TEST_STEAL_PID"); p != "" {
		_ = os.WriteFile(p, []byte(strconv.Itoa(os.Getpid())), 0o600)
	}
	self, err := os.Executable()
	if err != nil {
		return 3
	}
	c := exec.Command(self, helperFlag+"noop")
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Foreground: true, Ctty: 0}
	if err := c.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "steal: %v\n", err)
		return 3
	}
	return readLine()
}

// readLine reads one line from stdin and exits 0 when it is "go".
func readLine() int {
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil {
		fmt.Fprintf(os.Stderr, "read: %v\n", err)
		return 4
	}
	if strings.TrimSpace(line) != "go" {
		return 5
	}
	return 0
}

// leadBackgroundInit is a session leader on its terminal, stdin, that runs
// the init in a background group of its own, so the init does not own the
// terminal. It writes the init's pid to stderr and exits with its status.
func leadBackgroundInit() int {
	self, err := os.Executable()
	if err != nil {
		return 3
	}
	c := exec.Command(self, "--", self, helperFlag+"read")
	c.Env = append(os.Environ(), asInitEnv+"=1", "GORACE=atexit_sleep_ms=0")
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := c.Start(); err != nil {
		return 3
	}
	fmt.Fprintf(os.Stderr, "init=%d\n", c.Process.Pid)
	if err := c.Wait(); err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode()
		}
		return 3
	}
	return 0
}

// A command left behind a group a descendant put in front of the terminal
// stops on SIGTTIN when it reads. An init that owns the terminal gives the
// command the foreground back before it continues it, so the read goes
// through; SIGCONT alone would have it stop again, round and round.
func TestInitGivesTheTerminalBackOnSIGTTIN(t *testing.T) {
	master, slave := openTestPTY(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := initCommand(t, "--", self, helperFlag+"steal")
	// A failing init leaves the command looping: the test kills it.
	pidFile := filepath.Join(t.TempDir(), "steal")
	cmd.Env = append(cmd.Env, "HULL_TEST_STEAL_PID="+pidFile)
	t.Cleanup(func() {
		if b, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(string(b)); err == nil && pid > 0 {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	cmd.Stdin, cmd.Stdout = slave, slave
	var stderr lockedBuffer
	cmd.Stderr = &stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	// A command left running would hold stderr open past the init.
	cmd.WaitDelay = time.Second
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = io.Copy(io.Discard, master) }()
	if _, err := io.WriteString(master, "go\n"); err != nil {
		t.Fatal(err)
	}
	if got := waitTimeout(t, cmd, 10*time.Second); got != 0 {
		t.Fatalf("status %d, want 0; stderr %q", got, stderr.String())
	}
}

// An init that does not own the terminal leaves a command stopped by SIGTTIN
// stopped, and says so once, rather than continuing it into the same stop.
func TestInitLeavesABackgroundReadStopped(t *testing.T) {
	master, slave := openTestPTY(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	leader := exec.Command(self, helperFlag+"leader")
	leader.Stdin, leader.Stdout = slave, slave
	var stderr lockedBuffer
	leader.Stderr = &stderr
	leader.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := leader.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = io.Copy(io.Discard, master) }()
	_, _ = io.WriteString(master, "go\n")

	const said = "stays stopped"
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(stderr.String(), said) {
		if time.Now().After(deadline) {
			_ = leader.Process.Kill()
			_ = leader.Wait()
			t.Fatalf("the init did not report the stop; stderr %q", stderr.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(500 * time.Millisecond)
	out := stderr.String()
	if n := strings.Count(out, said); n != 1 {
		t.Errorf("the init reported the stop %d times, want once: %q", n, out)
	}
	var initPid int
	for _, line := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(line, "init="); ok {
			initPid, _ = strconv.Atoi(v)
		}
	}
	if initPid <= 0 {
		t.Fatalf("no init pid in %q", out)
	}
	// The command is stopped and the init waits: nothing ends on its own.
	// Killing the init orphans the command's stopped group, which the
	// kernel then hangs up.
	_ = syscall.Kill(initPid, syscall.SIGKILL)
	waitTimeout(t, leader, 10*time.Second)
}
