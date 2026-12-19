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
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/brig-sh/hull/pkg/store"
	"github.com/brig-sh/hull/pkg/telemetry"
	"github.com/urfave/cli/v3"
)

func TestSendEndOnceIsIdempotent(t *testing.T) {
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	st := &store.InstanceState{
		ID:        "end-once",
		Backend:   "vz",
		StartTime: time.Now().Add(-5 * time.Minute),
	}
	if _, err := s.CreateInstance(st.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveInstance(st); err != nil {
		t.Fatal(err)
	}

	// telemetryClient is nil here, so Send is a no-op; we assert the
	// persisted guard, which is the exactly-once contract.
	sendEndOnce(s, st)
	if !st.TelemetryEndSent {
		t.Fatal("first sendEndOnce must set the guard")
	}
	reloaded, err := s.GetInstance(st.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reloaded.TelemetryEndSent {
		t.Fatal("the guard must be persisted, not just in-memory")
	}

	// A second call (retried stop, or foreground exit after stop) must
	// not re-fire: it returns before touching state.
	before := reloaded.TelemetryEndSent
	sendEndOnce(s, reloaded)
	if reloaded.TelemetryEndSent != before {
		t.Fatal("second sendEndOnce must be a no-op")
	}
}

func TestErrorClassIsCoarseAndStable(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"nil", nil, ""},
		{"canceled", context.Canceled, "canceled"},
		{"deadline", fmt.Errorf("wrap: %w", context.DeadlineExceeded), "canceled"},
		{"not found", fmt.Errorf("open x: %w", os.ErrNotExist), "not-found"},
		{"permission", fmt.Errorf("open y: %w", os.ErrPermission), "permission"},
		{"network", &net.OpError{Op: "dial", Err: fmt.Errorf("refused")}, "network"},
		{"anything else", fmt.Errorf("instance not found: /Users/someone/secret"), "other"},
	}
	for _, tc := range cases {
		if got := errorClass(tc.err); got != tc.want {
			t.Errorf("%s: errorClass = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestKnownCommandNeverSendsWhatTheUserTyped(t *testing.T) {
	root := &cli.Command{Commands: []*cli.Command{
		{Name: "run"},
		{Name: "ps", Aliases: []string{"ls"}},
	}}
	cases := []struct{ token, want string }{
		{"run", "run"},
		{"ls", "ls"},
		{"", ""},
		{"ubuntu:latest", unknownCommand},
		{"ghcr.io/example/private-thing:v1", unknownCommand},
		{"rnu", unknownCommand},
	}
	for _, tc := range cases {
		if got := knownCommand(root, tc.token); got != tc.want {
			t.Errorf("knownCommand(%q) = %q, want %q", tc.token, got, tc.want)
		}
	}
}

// The check above is only worth something if initTelemetry uses it: the
// command an event names is what initTelemetry records.
func TestInitTelemetryNamesOnlyARealCommand(t *testing.T) {
	t.Setenv("DO_NOT_TRACK", "1")
	prevArgs, prevClient, prevName := os.Args, telemetryClient, telemetryCmdName
	t.Cleanup(func() { os.Args, telemetryClient, telemetryCmdName = prevArgs, prevClient, prevName })
	root := &cli.Command{
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "store-dir", Value: t.TempDir()},
			&cli.BoolFlag{Name: "unattended"},
			&cli.BoolFlag{Name: "dnt"},
		},
		Commands: []*cli.Command{{Name: "run"}},
	}
	for token, want := range map[string]string{"run": "run", "ghcr.io/example/private-thing:v1": unknownCommand} {
		os.Args = []string{"hull", token}
		initTelemetry(root)
		if telemetryCmdName != want {
			t.Errorf("hull %s: command = %q, want %q", token, telemetryCmdName, want)
		}
	}
}

// hull version leaves telemetry alone, but --dnt is an opt-out the user asked
// for by name, and `hull --dnt version` is a natural way to give it. Skipping
// it with the rest would drop the answer without a word.
func TestDNTOnVersionStillRecordsTheOptOut(t *testing.T) {
	t.Setenv("DO_NOT_TRACK", "")
	t.Setenv(telemetry.EnvDisabled, "")
	t.Setenv(telemetry.EnvSuppress, "")
	t.Setenv(telemetry.EnvEndpoint, "http://127.0.0.1:1")
	t.Setenv("HOME", t.TempDir())
	prevArgs, prevClient, prevName := os.Args, telemetryClient, telemetryCmdName
	t.Cleanup(func() { os.Args, telemetryClient, telemetryCmdName = prevArgs, prevClient, prevName })
	store := t.TempDir()
	os.Args = []string{"hull", "--store-dir", store, "--dnt", "version"}
	captureVersionStdout(t, func() {
		if err := newApp().Run(context.Background(), os.Args); err != nil {
			t.Fatalf("hull --dnt version: %v", err)
		}
	})
	data, err := os.ReadFile(filepath.Join(store, "telemetry.json"))
	if err != nil {
		t.Fatalf("hull --dnt version recorded no opt-out: %v", err)
	}
	var st struct {
		Consent *bool `json:"consent"`
	}
	if err := json.Unmarshal(data, &st); err != nil || st.Consent == nil || *st.Consent {
		t.Fatalf("hull --dnt version recorded %s, want consent false", data)
	}
}

// A crash between reading --hypervisor and validating it would otherwise
// queue whatever was written there.
func TestCrashReportCarriesOnlyAKnownBackend(t *testing.T) {
	t.Setenv(telemetry.EnvDisabled, "")
	t.Setenv("DO_NOT_TRACK", "")
	t.Setenv(telemetry.EnvSuppress, "")
	// A build with no endpoint queues nothing. Nothing listens on this one.
	t.Setenv(telemetry.EnvEndpoint, "http://127.0.0.1:1")
	dir := t.TempDir()
	prevClient, prevBackend := telemetryClient, telemetryBackend
	t.Cleanup(func() { telemetryClient, telemetryBackend = prevClient, prevBackend })
	telemetryClient = telemetry.Init(telemetry.Config{StoreDir: dir, Version: "0.0.0-test"})
	if !telemetryClient.Enabled() {
		t.Fatal("test telemetry client is disabled; it would assert nothing")
	}
	telemetryBackend = "ghcr.io/example/private-thing:v1"

	queueCrash("boom", []byte("goroutine 1 [running]:\n"))

	files, _ := filepath.Glob(filepath.Join(dir, "crashes", "*.json"))
	if len(files) != 1 {
		t.Fatalf("want one queued report, got %v", files)
	}
	body, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "private-thing") || !strings.Contains(string(body), `"backend":"unknown"`) {
		t.Fatalf("the report carries the raw backend:\n%s", body)
	}
}

// The default store is a mountpoint, so its telemetry state lives next to it.
// Any other --store-dir keeps its state inside, as it always has.
func TestTelemetryStateLivesOutsideTheDefaultStore(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	custom := t.TempDir()
	t.Chdir(home)
	for store, want := range map[string]string{
		filepath.Join(home, ".hull", "store"):       filepath.Join(home, ".hull"),
		filepath.Join(home, ".hull", "store") + "/": filepath.Join(home, ".hull"),
		".hull/./store": filepath.Join(home, ".hull"),
		custom:          custom,
	} {
		root := &cli.Command{Flags: []cli.Flag{&cli.StringFlag{Name: "store-dir", Value: store}}}
		if got := telemetryStateDir(root); got != want {
			t.Errorf("--store-dir %s: state in %q, want %q", store, got, want)
		}
	}
}

// telemetryFixture points telemetry at a server that counts its requests and
// answers them through handler, enables a client on a fresh state directory,
// and counts the uploaders the code under test starts. Nothing is started.
func telemetryFixture(t *testing.T, handler http.HandlerFunc) (dir string, requests, uploaders *atomic.Int32) {
	t.Helper()
	requests, uploaders = new(atomic.Int32), new(atomic.Int32)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if handler != nil {
			handler(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv(telemetry.EnvDisabled, "")
	t.Setenv("DO_NOT_TRACK", "")
	t.Setenv(telemetry.EnvSuppress, "")
	t.Setenv(telemetry.EnvDebug, "")
	t.Setenv(telemetry.EnvEndpoint, srv.URL)
	dir = t.TempDir()
	prevClient, prevName, prevDir, prevStart := telemetryClient, telemetryCmdName, telemetryDir, startUploader
	t.Cleanup(func() {
		telemetryClient, telemetryCmdName, telemetryDir, startUploader = prevClient, prevName, prevDir, prevStart
	})
	telemetryClient = telemetry.Init(telemetry.Config{StoreDir: dir, Version: "0.0.0-test"})
	telemetryCmdName, telemetryDir = "exec", dir
	startUploader = func() { uploaders.Add(1) }
	return dir, requests, uploaders
}

func outboxFiles(t *testing.T, dir string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "outbox", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// An exit that waited for the POST took as long as the endpoint did, on every
// command. The endpoint here never answers within the test.
func TestCommandEventIsQueuedAndTheExitDoesNotWaitForTheEndpoint(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	dir, requests, uploaders := telemetryFixture(t, func(http.ResponseWriter, *http.Request) { <-release })
	if !telemetryClient.Enabled() {
		t.Fatal("test telemetry client is disabled; it would assert nothing")
	}

	start := time.Now()
	sendCommandEvent("ok", "")
	if took := time.Since(start); took > telemetry.FlushTimeout/4 {
		t.Fatalf("the exit path took %v; it waited for the endpoint", took)
	}

	files := outboxFiles(t, dir)
	if len(files) != 1 {
		t.Fatalf("want one queued command event, got %v", files)
	}
	body, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), `"command":"exec"`) || !strings.Contains(string(body), `"outcome":"ok"`) {
		t.Fatalf("the queued event is not the command event:\n%s", body)
	}
	if n := uploaders.Load(); n != 1 {
		t.Fatalf("started %d uploaders, want 1", n)
	}
	if n := requests.Load(); n != 0 {
		t.Fatalf("this process made %d requests to the endpoint, want 0", n)
	}
}

func TestCommandEventWithTelemetryOffQueuesNothingAndStartsNoUploader(t *testing.T) {
	dir, requests, uploaders := telemetryFixture(t, nil)
	t.Setenv("DO_NOT_TRACK", "1")
	telemetryClient = telemetry.Init(telemetry.Config{StoreDir: dir, Version: "0.0.0-test"})

	sendCommandEvent("ok", "")

	if files := outboxFiles(t, dir); len(files) != 0 {
		t.Fatalf("an opted-out command queued %v", files)
	}
	if u, r := uploaders.Load(), requests.Load(); u != 0 || r != 0 {
		t.Fatalf("an opted-out command started %d uploaders and made %d requests", u, r)
	}
}

// Debug mode prints an event and sends none. An event left in the outbox
// would be sent by a later run.
func TestCommandEventInDebugModeIsNotQueued(t *testing.T) {
	dir, requests, uploaders := telemetryFixture(t, nil)
	t.Setenv(telemetry.EnvDebug, "1")
	telemetryClient = telemetry.Init(telemetry.Config{StoreDir: dir, Version: "0.0.0-test"})

	sendCommandEvent("ok", "")

	if files := outboxFiles(t, dir); len(files) != 0 {
		t.Fatalf("debug mode queued %v", files)
	}
	if u, r := uploaders.Load(), requests.Load(); u != 0 || r != 0 {
		t.Fatalf("debug mode started %d uploaders and made %d requests", u, r)
	}
}

func TestFlushUploadsTheQueuedCommandEvent(t *testing.T) {
	dir, requests, _ := telemetryFixture(t, nil)
	sendCommandEvent("ok", "")
	if len(outboxFiles(t, dir)) != 1 {
		t.Fatal("no command event was queued; the flush would assert nothing")
	}

	flushTelemetry(dir)

	if n := requests.Load(); n != 1 {
		t.Fatalf("the flush made %d requests, want 1", n)
	}
	if files := outboxFiles(t, dir); len(files) != 0 {
		t.Fatalf("a delivered event is still queued: %v", files)
	}
}

// The uploader inherits the environment of the command that started it. An
// opt-out there must stop the upload of an event queued before it.
func TestFlushSendsNothingUnderAnOptOut(t *testing.T) {
	dir, requests, _ := telemetryFixture(t, nil)
	sendCommandEvent("ok", "")
	if len(outboxFiles(t, dir)) != 1 {
		t.Fatal("no command event was queued; the flush would assert nothing")
	}

	for _, optOut := range []string{"DO_NOT_TRACK", telemetry.EnvDisabled, telemetry.EnvSuppress} {
		t.Run(optOut, func(t *testing.T) {
			t.Setenv(optOut, "1")
			flushTelemetry(dir)
			if n := requests.Load(); n != 0 {
				t.Fatalf("the flush made %d requests under %s=1, want 0", n, optOut)
			}
			if len(outboxFiles(t, dir)) != 1 {
				t.Fatalf("the flush removed the queued event under %s=1", optOut)
			}
		})
	}
}

// The uploader must not have a terminal to read or write, and must not die
// with the session of the command that started it.
func TestUploaderRunsFlushInASessionOfItsOwn(t *testing.T) {
	cmd := uploaderCmd("/opt/hull", "/state")
	want := []string{"/opt/hull", "telemetry", "flush", "--state-dir", "/state"}
	if strings.Join(cmd.Args, " ") != strings.Join(want, " ") {
		t.Fatalf("uploader argv = %v, want %v", cmd.Args, want)
	}
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setsid {
		t.Fatal("the uploader does not start a session of its own")
	}
	if cmd.Stdin != nil || cmd.Stdout != nil || cmd.Stderr != nil || cmd.Dir != "/" {
		t.Fatalf("the uploader inherits stdio or a directory: %+v", cmd)
	}
}

// A crash report or an event of brig's waits in a queue for the next command.
// That command must start an upload of it at init, and only then.
func TestInitStartsAnUploaderOnlyForANonEmptyQueue(t *testing.T) {
	dir, requests, uploaders := telemetryFixture(t, nil)

	uploadQueued()
	if n := uploaders.Load(); n != 0 {
		t.Fatalf("started %d uploaders for empty queues, want 0", n)
	}

	if telemetryClient.Queue("command", map[string]string{"command": "run"}) == "" {
		t.Fatal("Queue wrote nothing; the rest would assert nothing")
	}
	uploadQueued()
	if n := uploaders.Load(); n != 1 {
		t.Fatalf("started %d uploaders for a queued event, want 1", n)
	}

	// An opted-out command starts none, whatever is on disk.
	t.Setenv("DO_NOT_TRACK", "1")
	telemetryClient = telemetry.Init(telemetry.Config{StoreDir: dir, Version: "0.0.0-test"})
	uploadQueued()
	if n := uploaders.Load(); n != 1 {
		t.Fatalf("an opted-out command started an uploader (%d in total, want 1)", n)
	}
	if n := requests.Load(); n != 0 {
		t.Fatalf("init made %d requests to the endpoint, want 0", n)
	}
}

// Debug mode prints the queues to the command's own stderr. An uploader has
// no stderr, so none is started, and nothing is sent or taken off the queue.
func TestInitInDebugModePrintsTheQueueAndStartsNoUploader(t *testing.T) {
	dir, requests, uploaders := telemetryFixture(t, nil)
	if telemetryClient.Queue("command", map[string]string{"command": "run"}) == "" {
		t.Fatal("Queue wrote nothing; the rest would assert nothing")
	}
	t.Setenv(telemetry.EnvDebug, "1")
	var printed strings.Builder
	telemetryClient = telemetry.Init(telemetry.Config{StoreDir: dir, Version: "0.0.0-test", Stderr: &printed})

	uploadQueued()
	telemetryClient.Flush(telemetry.FlushTimeout)

	if !strings.Contains(printed.String(), `"command":"run"`) {
		t.Errorf("debug mode did not print the queued event: %q", printed.String())
	}
	if u, r := uploaders.Load(), requests.Load(); u != 0 || r != 0 {
		t.Errorf("debug mode started %d uploaders and made %d requests", u, r)
	}
	if len(outboxFiles(t, dir)) != 1 {
		t.Error("debug mode took the event off the queue")
	}
}
