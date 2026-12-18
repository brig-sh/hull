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
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"github.com/brig-sh/hull/internal/procinit"
)

// The Windows tests that need a second process run this test binary again,
// told what to be by HULL_TEST_HELPER. A helper stands in for hvi: it sleeps
// until it is ended, which is all the process-handling code asks of one.
const (
	helperEnv       = "HULL_TEST_HELPER"
	helperJobEnv    = "HULL_TEST_JOB"
	helperInherit   = "HULL_TEST_INHERIT"
	helperOutEnv    = "HULL_TEST_OUT"
	helperProbeEnv  = "HULL_TEST_PROBE_JOB"
	helperSleepTime = 3 * time.Minute
)

func TestMain(m *testing.M) {
	// The init inherits its command's environment, so the variables below
	// can be set in an init's process too. The argument check comes first.
	if len(os.Args) > 1 && os.Args[1] == procinit.CommandName {
		os.Exit(procinit.Main(os.Args[2:]))
	}
	if len(os.Args) >= 3 && os.Args[1] == ctrlEventCommandName {
		pid, rec, err := parseCtrlEventArgs(os.Args[2:])
		if err == nil {
			err = sendCtrlBreak(pid, rec)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	// The live AppContainer tests run this binary as hull, as the probe in
	// the test image, and as the relay and host process hull starts from a
	// copy of itself.
	if os.Getenv(liveProbeEnv) != "" {
		os.Exit(liveProbe(os.Args[1:]))
	}
	if os.Getenv(liveAsHullEnv) != "" || (len(os.Args) > 1 && os.Args[1] == "__relay") ||
		slices.Contains(os.Args, "__process-host") {
		main()
		os.Exit(0)
	}
	switch os.Getenv(helperEnv) {
	case "sleep":
		helperSleep()
	case "interrupt":
		helperInterrupt()
	case "creator":
		helperCreator()
	}
	os.Exit(m.Run())
}

// helperSleep optionally records whether it is in the job named by
// HULL_TEST_PROBE_JOB, as its first act, and then sleeps.
func helperSleep() {
	if name := os.Getenv(helperProbeEnv); name != "" {
		result := "error"
		if p, err := windows.UTF16PtrFromString(name); err == nil {
			if job, err := openJobObject(jobObjectQuery, p); err == nil {
				if in, err := isProcessInJob(windows.CurrentProcess(), job); err == nil {
					result = strconv.FormatBool(in)
				}
			}
		}
		_ = os.WriteFile(os.Getenv(helperOutEnv), []byte(result), 0o600)
	}
	time.Sleep(helperSleepTime)
	os.Exit(0)
}

// helperInterrupt waits for a console interrupt, as hvi does for a console
// control event, records that it got one and exits 0.
func helperInterrupt() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, os.Interrupt)
	_ = os.WriteFile(os.Getenv(helperOutEnv), []byte("waiting"), 0o600)
	select {
	case <-ch:
		_ = os.WriteFile(os.Getenv(helperOutEnv), []byte("interrupted"), 0o600)
		os.Exit(0)
	case <-time.After(helperSleepTime):
		os.Exit(3)
	}
}

// helperCreator creates the job HULL_TEST_JOB, starts a sleeping helper in
// it, prints that helper's pid and exits, so the job outlives its creator
// or does not.
func helperCreator() {
	fail := func(err error) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	name := os.Getenv(helperJobEnv)
	job, err := createJob(name, false)
	if err != nil {
		fail(err)
	}
	nul, err := openNUL()
	if err != nil {
		fail(err)
	}
	self, err := os.Executable()
	if err != nil {
		fail(err)
	}
	proc, err := spawnInJob(spawnSpec{
		Args:       []string{self},
		Env:        append(os.Environ(), helperEnv+"=sleep", helperProbeEnv+"="+name),
		Stdin:      nul,
		Stdout:     nul,
		Stderr:     nul,
		Job:        job,
		InheritJob: os.Getenv(helperInherit) == "1",
	})
	if err != nil {
		fail(err)
	}
	fmt.Println(proc.Pid)
	os.Exit(0)
}

// hviCopy copies this test binary to a directory as hvi.exe, so that a
// process started from it is one hull takes for an hvi.
func hviCopy(t *testing.T) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.Open(self)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Close() }()
	dst := filepath.Join(t.TempDir(), "hvi.exe")
	out, err := os.Create(dst)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, src); err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	return dst
}

// startHelper starts exe as a helper in a fresh job and returns its pid. The
// job and the process are ended when the test is.
func startHelper(t *testing.T, exe, mode string, extraEnv []string, flags uint32) (pid int, job windows.Handle) {
	t.Helper()
	job, err := createJob(jobObjectName(t.TempDir(), "helper"), true)
	if err != nil {
		t.Fatal(err)
	}
	nul, err := openNUL()
	if err != nil {
		t.Fatal(err)
	}
	proc, err := spawnInJob(spawnSpec{
		Args:   []string{exe},
		Env:    append(append(os.Environ(), helperEnv+"="+mode), extraEnv...),
		Stdin:  nul,
		Stdout: nul,
		Stderr: nul,
		Job:    job,
		Flags:  flags,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = terminateJob(job, 1)
		_ = windows.CloseHandle(proc.Process)
		_ = windows.CloseHandle(job)
		_ = windows.CloseHandle(nul)
	})
	return int(proc.Pid), job
}

// probeHTTPGet fetches target through the proxy the environment names, as
// an HTTP client in a process instance does, and returns the status code.
// Go sends a request for localhost or a loopback address past the proxy,
// so a target that must go through it has another name.
func probeHTTPGet(target string) (int, error) {
	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyFromEnvironment},
		Timeout:   10 * time.Second,
	}
	resp, err := client.Get(target)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, nil
}

// probeDirectProxy dials the port of the environment's HTTP_PROXY on the
// host's 127.0.0.1, where the gateway listens, past the relay.
func probeDirectProxy() error {
	u, err := url.Parse(os.Getenv("HTTP_PROXY"))
	if err != nil || u.Port() == "" {
		return fmt.Errorf("HTTP_PROXY %q names no port", os.Getenv("HTTP_PROXY"))
	}
	c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", u.Port()), 4*time.Second)
	if err != nil {
		return err
	}
	return c.Close()
}

// waitFile polls for a file with the content want.
func waitFile(t *testing.T, path, want string, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	var got []byte
	for time.Now().Before(deadline) {
		got, _ = os.ReadFile(path)
		if string(got) == want {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s holds %q after %v, want %q", path, got, within, want)
}
