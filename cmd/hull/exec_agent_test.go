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

//go:build darwin || windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/NOFireAI/urunit/go/agentproto"
	"github.com/urfave/cli/v3"
)

// A fake guest agent: it listens where hull dials, speaks pkg/agentproto,
// and keeps what the client sent. The exec tests run hull exec in a child
// process, since it ends in os.Exit.

const execChildEnv = "HULL_TEST_EXEC_CHILD"

// TestExecChild is the child process of the exec tests. In the test run
// proper it does nothing.
func TestExecChild(t *testing.T) {
	if os.Getenv(execChildEnv) != "1" {
		t.Skip("only runs as the child of an exec test")
	}
	var args []string
	if err := json.Unmarshal([]byte(os.Getenv(execChildEnv+"_ARGS")), &args); err != nil {
		fatal(err)
	}
	root := &cli.Command{
		Name:     "hull",
		Flags:    []cli.Flag{&cli.StringFlag{Name: "store-dir"}},
		Commands: []*cli.Command{execCommand()},
	}
	if err := root.Run(context.Background(), append([]string{"hull"}, args...)); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
	os.Exit(0)
}

type execResult struct {
	stdout, stderr string
	code           int
}

// runExecChild runs `hull --store-dir <dir> <args...>` in a child process
// with stdin as given.
func runExecChild(t *testing.T, dir string, stdin string, args ...string) execResult {
	t.Helper()
	return runExecChildWith(t, dir, func(c *exec.Cmd) { c.Stdin = strings.NewReader(stdin) }, args...)
}

// runExecChildWith is runExecChild with the child's command set up by
// setup, which may attach stdin and stdout to a console. A stream it leaves
// unset is captured.
func runExecChildWith(t *testing.T, dir string, setup func(*exec.Cmd), args ...string) execResult {
	t.Helper()
	full, err := json.Marshal(append([]string{"--store-dir", dir}, args...))
	if err != nil {
		t.Fatal(err)
	}
	c := exec.Command(os.Args[0], "-test.run=^TestExecChild$")
	c.Env = append(os.Environ(), execChildEnv+"=1", execChildEnv+"_ARGS="+string(full))
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	setup(c)
	done := make(chan error, 1)
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { done <- c.Wait() }()
	select {
	case err = <-done:
	case <-time.After(30 * time.Second):
		_ = c.Process.Kill()
		t.Fatalf("exec child did not finish; stdout %q stderr %q", out.String(), errb.String())
	}
	res := execResult{stdout: out.String(), stderr: errb.String()}
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee):
		res.code = ee.ExitCode()
	default:
		t.Fatal(err)
	}
	return res
}

func TestExecWithoutTTY(t *testing.T) {
	dir, sock := runningInstance(t, "e1", "running", "1000")
	sess := &session{}
	serveFakeAgent(t, sock, func(c net.Conn) {
		serveSession(c, sess, func(c net.Conn) {
			_ = agentproto.WriteFrame(c, agentproto.TypeStdout, 1, []byte("to-stdout"))
			_ = agentproto.WriteFrame(c, agentproto.TypeStderr, 1, []byte("to-stderr"))
			_ = agentproto.WriteJSON(c, agentproto.TypeExit, 1, agentproto.Exit{Code: 7})
		})
	})

	res := runExecChild(t, dir, "piped input\n",
		"exec", "--cwd", "/work", "--env", "A=b,c", "e1", "--", "/bin/sh", "-c", "echo EXEC-OK; exit 7")
	if res.code != 7 {
		t.Fatalf("exit code %d, want 7; stderr %q", res.code, res.stderr)
	}
	if res.stdout != "to-stdout" || res.stderr != "to-stderr" {
		t.Fatalf("output not relayed on both streams: stdout %q stderr %q", res.stdout, res.stderr)
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	req := sess.open
	if !sess.opened {
		t.Fatal("no open request reached the agent")
	}
	if got, want := strings.Join(req.Argv, "|"), "/bin/sh|-c|echo EXEC-OK; exit 7"; got != want {
		t.Errorf("argv %q, want %q", got, want)
	}
	if req.Cwd != "/work" {
		t.Errorf("cwd %q", req.Cwd)
	}
	if req.User != "1000:1000" {
		t.Errorf("user %q, want the image's 1000:1000", req.User)
	}
	if req.TTY {
		t.Errorf("a session without -t asked for a tty: %+v", req)
	}
	found := false
	for _, e := range req.Env {
		if e == "A=b,c" {
			found = true
		}
	}
	if !found {
		t.Errorf("env %q lacks A=b,c", req.Env)
	}
	if sess.stdin.String() != "piped input\n" {
		t.Errorf("stdin relayed as %q", sess.stdin.String())
	}
	if !sess.closed {
		t.Error("stdin was not closed after the input ended")
	}
}

func TestExecUserFlagOverridesImageUser(t *testing.T) {
	dir, sock := runningInstance(t, "e2", "running", "1000")
	sess := &session{}
	serveFakeAgent(t, sock, func(c net.Conn) {
		serveSession(c, sess, func(c net.Conn) {
			_ = agentproto.WriteJSON(c, agentproto.TypeExit, 1, agentproto.Exit{Code: 0})
		})
	})
	res := runExecChild(t, dir, "", "exec", "--user", "root", "e2", "--", "id")
	if res.code != 0 {
		t.Fatalf("exit %d, stderr %q", res.code, res.stderr)
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.open.User != "root" {
		t.Errorf("user %q, want root", sess.open.User)
	}
}

func TestExecAgentErrorIsSanitised(t *testing.T) {
	dir, sock := runningInstance(t, "e3", "running", "0")
	sess := &session{}
	serveFakeAgent(t, sock, func(c net.Conn) {
		serveSession(c, sess, func(c net.Conn) {
			_ = agentproto.WriteJSON(c, agentproto.TypeError, 1,
				agentproto.Error{Message: "no such file\x1b]52;c;?\x07"})
		})
	})
	res := runExecChild(t, dir, "", "exec", "e3", "--", "/nope")
	if res.code != 1 {
		t.Fatalf("exit %d, want 1; stderr %q", res.code, res.stderr)
	}
	if !strings.Contains(res.stderr, "guest agent: no such file") {
		t.Errorf("the agent's error is not surfaced: %q", res.stderr)
	}
	if strings.ContainsRune(res.stderr, 0x1b) || strings.ContainsRune(res.stderr, 0x07) {
		t.Errorf("control bytes of the guest reached the terminal: %q", res.stderr)
	}
}

func TestExecLostConnection(t *testing.T) {
	dir, sock := runningInstance(t, "e4", "running", "0")
	sess := &session{}
	serveFakeAgent(t, sock, func(c net.Conn) {
		serveSession(c, sess, func(net.Conn) {}) // hangs up without an exit
	})
	res := runExecChild(t, dir, "", "exec", "e4", "true")
	if res.code != 1 || !strings.Contains(res.stderr, "connection to guest agent lost") {
		t.Fatalf("exit %d, stderr %q", res.code, res.stderr)
	}
}

func TestExecWithoutAgentOrInstance(t *testing.T) {
	dir, _ := runningInstance(t, "e5", "running", "0")
	res := runExecChild(t, dir, "", "exec", "e5", "true")
	if res.code != 1 || !strings.Contains(res.stderr, "cannot reach guest agent at ") {
		t.Errorf("no agent: exit %d, stderr %q", res.code, res.stderr)
	}

	dir, _ = runningInstance(t, "e6", "stopped", "0")
	res = runExecChild(t, dir, "", "exec", "e6", "true")
	if res.code != 1 || !strings.Contains(res.stderr, "instance e6 is not running (status: stopped)") {
		t.Errorf("stopped: exit %d, stderr %q", res.code, res.stderr)
	}
	res = runExecChild(t, dir, "", "exec", "nope", "true")
	if res.code != 1 || !strings.Contains(res.stderr, "instance not found: nope") {
		t.Errorf("unknown: exit %d, stderr %q", res.code, res.stderr)
	}
}
