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

// The tests here type at an interactive shell on a real terminal, which
// script(1) makes, and run hull from it as a user does: this test binary,
// re-executed as hull (RunAsHullEnv). They check that a process instance's
// output reaches the terminal through the filter, that hull leaves the
// terminal to the commands of its pipeline and to the shell's job control,
// and that what an exec leaves cannot read what the user types after.

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/brig-sh/hull/internal/hostproc"
)

// ptyShell is an interactive bash on a terminal script(1) made, with $HULLT
// naming hull and $HULLT_STORE the store.
type ptyShell struct {
	t   *testing.T
	in  interface{ Write([]byte) (int, error) }
	mu  sync.Mutex
	out bytes.Buffer
}

func (p *ptyShell) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.out.Write(b)
}

// output is everything the terminal showed so far, carriage returns dropped.
func (p *ptyShell) output() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return strings.ReplaceAll(p.out.String(), "\r", "")
}

// send types s at the terminal.
func (p *ptyShell) send(s string) {
	p.t.Helper()
	if _, err := p.in.Write([]byte(s)); err != nil {
		p.t.Fatalf("typing %q: %v", s, err)
	}
}

// waitFor waits until the terminal showed want, and fails the test with
// what it showed if it does not within liveWait.
func (p *ptyShell) waitFor(want string) {
	p.t.Helper()
	deadline := time.Now().Add(liveWait)
	for !strings.Contains(p.output(), want) {
		if time.Now().After(deadline) {
			p.t.Fatalf("the terminal never showed %q:\n%s", want, p.output())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// newPTYShell starts the shell for a store.
func newPTYShell(t *testing.T, storeDir string) *ptyShell {
	t.Helper()
	if _, err := os.Stat("/usr/bin/script"); err != nil {
		t.Skipf("no script(1): %v", err)
	}
	// This test binary, by its path: liveHull sets os.Args[0] to "hull",
	// which PATH would resolve to whatever hull is installed.
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	c := exec.Command("/usr/bin/script", "-q", "/dev/null", "/bin/bash", "--norc", "--noprofile", "-i")
	c.Env = append(os.Environ(), RunAsHullEnv+"=1", "HULLT="+self, "HULLT_STORE="+storeDir, "PS1=$ ",
		"HISTFILE=/dev/null", "BASH_SILENCE_DEPRECATION_WARNING=1", "DO_NOT_TRACK=1", "TERM=xterm")
	in, err := c.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	p := &ptyShell{t: t, in: in}
	c.Stdout, c.Stderr = p, p
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = in.Write([]byte("\nexit\n"))
		_ = in.Close()
		done := make(chan struct{})
		go func() {
			_ = c.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = c.Process.Kill()
			<-done
		}
	})
	p.send("echo shell-$((40+2))\n")
	p.waitFor("shell-42")
	return p
}

// An exec's and a foreground run's output reach the terminal through the
// filter, as a microVM's does: a clipboard query, a device attributes query
// and a DCS string are gone, and the text around them is there.
func TestLivePTYOutputIsFiltered(t *testing.T) {
	storeDir := liveStore(t, false)
	liveRun(t, storeDir, "box", "--exec-host", "/bin/sleep", "--", "300")
	p := newPTYShell(t, storeDir)
	const queries = `printf "a\033]52;c;?\007b\033[cc\033P+q544e\033\\\\d"; echo; echo seen-$((6*7))`
	p.send(`"$HULLT" --store-dir "$HULLT_STORE" exec box -- /bin/sh -c '` + queries + `'; echo exec-rc=$?` + "\n")
	p.waitFor("exec-rc=0")
	p.send(`"$HULLT" --store-dir "$HULLT_STORE" run --isolation process --name fg --exec-host /bin/sh -- -c '` +
		queries + `'; echo run-rc=$?` + "\n")
	p.waitFor("run-rc=0")
	t.Cleanup(func() { _, _ = liveHull(storeDir, "rm", "--force", "fg") })
	out := p.output()
	if n := strings.Count(out, "abcd\nseen-42"); n != 2 {
		t.Errorf("the text around the queries reached the terminal %d time(s), want 2:\n%q", n, out)
	}
	for _, seq := range []string{"\x1b]52", "\x1b[c", "\x1bP"} {
		if strings.Contains(out, seq) {
			t.Errorf("%q reached the terminal:\n%q", seq, out)
		}
	}
}

// A pager after hull in a pipeline keeps the terminal: while hull's command
// still runs, it sets the terminal's modes, which it could not if hull had
// given the terminal to a group of its own, and then reads a key from it.
func TestLivePTYPagerAfterHullKeepsTheTerminal(t *testing.T) {
	storeDir := liveStore(t, false)
	liveRun(t, storeDir, "box", "--exec-host", "/bin/sleep", "--", "300")
	p := newPTYShell(t, storeDir)
	const pager = `stty raw -echo </dev/tty && echo pager-raw; c=$(dd bs=1 count=1 </dev/tty 2>/dev/null); ` +
		`stty sane </dev/tty; cat; echo pager-got-$c`
	p.send(`"$HULLT" --store-dir "$HULLT_STORE" exec box -- /bin/sh -c 'sleep 2; echo piped-$((1+1))' | ` +
		`/bin/sh -c '` + pager + `'` + "\n")
	p.waitFor("pager-raw")
	// The key goes once hull has returned: until then hull, reading its
	// stdin, would take it, as ssh does.
	time.Sleep(3 * time.Second)
	p.send("x")
	p.waitFor("pager-got-x")
	out := p.output()
	if !strings.Contains(out, "piped-2") || strings.Contains(out, "Stopped") {
		t.Errorf("want the exec's output and no stopped job:\n%s", out)
	}
}

// A run started in the background stops on the terminal, as any job that
// wants it does, and once fg brings it back it reads what the user types.
// Stopped again with SIGTSTP, it gives the terminal its modes back, and fg
// continues it where it was.
func TestLivePTYBackgroundRunGetsInputAfterFg(t *testing.T) {
	storeDir := liveStore(t, false)
	p := newPTYShell(t, storeDir)
	t.Cleanup(func() { _, _ = liveHull(storeDir, "rm", "--force", "bg") })
	p.send(`"$HULLT" --store-dir "$HULLT_STORE" run --isolation process --name bg --exec-host /bin/sh -- -c ` +
		`'read a; echo first-$a; read b; echo second-$b' & echo hull-pid=$!` + "\n")
	p.waitFor("hull-pid=")
	p.send("sleep 1; jobs\n")
	p.waitFor("Stopped")
	p.send("fg\n")
	time.Sleep(time.Second)
	p.send("one\n")
	p.waitFor("first-one")

	// SIGTSTP to hull itself, as `kill -TSTP` sends it: the terminal is the
	// shell's again, in the modes it had, and fg continues the run.
	m := regexp.MustCompile(`hull-pid=([0-9]+)\n`).FindStringSubmatch(p.output())
	if m == nil {
		t.Fatalf("no hull pid in %q", p.output())
	}
	pid, err := strconv.Atoi(m[1])
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(pid, syscall.SIGTSTP); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	p.send("echo shell-again-$((2+3)); stty -a | grep -o -- '-icanon\\|icanon' | head -1\n")
	p.waitFor("shell-again-5")
	p.send("fg\n")
	time.Sleep(time.Second)
	p.send("two\n")
	p.waitFor("second-two")
	out := p.output()
	if i := strings.Index(out, "shell-again-5\n"); i < 0 || !strings.HasPrefix(out[i+len("shell-again-5\n"):], "icanon") {
		t.Errorf("the shell had the terminal back in raw mode after hull stopped:\n%s", out)
	}
}

// A Ctrl-C typed at the terminal reaches the exec's command through its
// pseudo-terminal.
func TestLivePTYCtrlCReachesTheCommand(t *testing.T) {
	storeDir := liveStore(t, false)
	liveRun(t, storeDir, "box", "--exec-host", "/bin/sleep", "--", "300")
	p := newPTYShell(t, storeDir)
	p.send(`"$HULLT" --store-dir "$HULLT_STORE" exec box -- /bin/sh -c ` +
		`'trap "echo caught-$((3+4)); exit 7" INT; echo ready-$((1+1)); while :; do sleep 1; done'; echo exec-rc=$?` + "\n")
	// The markers are computed, so the echo of the typed line, which the
	// terminal shows before hull has even started, never matches them.
	p.waitFor("ready-2")
	p.send("\x03")
	p.waitFor("caught-7")
	p.waitFor("exec-rc=7")
}

// What an exec leaves running cannot read what the user types after the exec
// returns, even one that left the exec's group and session, cleared its
// environment and lost its parent: the exec's end finds it by the exec's
// sandbox marker and stops it, and its terminal was the exec's own, which
// went with the exec's command.
func TestLivePTYExecLeftoverCannotReadTheTerminal(t *testing.T) {
	storeDir := liveStore(t, false)
	s, state := liveRun(t, storeDir, "box", "--exec-host", "/bin/sleep", "--", "300")
	home := realOf(t, processHomeDir(s, state.ID))
	leak := filepath.Join(home, "leak")
	p := newPTYShell(t, storeDir)
	// The parent waits for the child's pid file, so the leftover is there,
	// in a session of its own, when the exec's command ends.
	p.send(`"$HULLT" --store-dir "$HULLT_STORE" exec box -- /usr/bin/perl -MPOSIX -e 'my $h = $ENV{HOME}; ` +
		`if (fork) { select(undef, undef, undef, 0.05) until -e "$h/pid"; exit } POSIX::setsid(); ` +
		`open(F, ">", "$h/pid.tmp") or die; print F $$; close F; rename("$h/pid.tmp", "$h/pid"); ` +
		`exec "/usr/bin/env", "-i", "/bin/sh", "-c", "sleep 1; /bin/cat > \$0/leak", $h'` +
		`; echo exec-rc=$?` + "\n")
	p.waitFor("exec-rc=0")
	data, err := os.ReadFile(filepath.Join(home, "pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hostproc.StartTime(pid); err == nil {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatalf("the exec's leftover %d outlived the exec", pid)
	}
	time.Sleep(1500 * time.Millisecond)
	p.send("typed-secret\n")
	p.waitFor("typed-secret: command not found")
	time.Sleep(500 * time.Millisecond)
	if data, err := os.ReadFile(leak); err == nil {
		t.Errorf("the exec's leftover got as far as its read: %q", data)
	}
}
