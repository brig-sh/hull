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
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/urfave/cli/v3"
	"golang.org/x/sys/windows"

	"github.com/brig-sh/hull/pkg/store"
)

// A foreground hvi with a console on stdin shares it and leads no group. With
// none it gets a hidden console and a group of its own, as a detached one
// does, and only that hvi is one a console event may be sent to.
func TestForegroundCreationFlags(t *testing.T) {
	if f := foregroundCreationFlags(true); f != 0 || leadsGroup(f) {
		t.Fatalf("with a console on stdin: flags %#x, leads a group %v; want 0 and false", f, leadsGroup(f))
	}
	f := foregroundCreationFlags(false)
	if f&windows.CREATE_NO_WINDOW == 0 || !leadsGroup(f) {
		t.Fatalf("with no console on stdin: flags %#x; want a hidden console and a group of its own", f)
	}
	if !leadsGroup(detachedCreationFlags) {
		t.Fatal("a detached hvi does not lead a group")
	}
}

// A Ctrl-C at hull's console does not reach an hvi on a console of its own,
// so the run sends it the console event, and it stops as it would on the
// Ctrl-C. An hvi that leads no group is not sent it.
func TestRequestRunStopReachesAnHviOnItsOwnConsole(t *testing.T) {
	hvi := hviCopy(t)
	out := filepath.Join(t.TempDir(), "state.txt")
	before := time.Now().Add(-time.Second)
	pid, _ := startHelper(t, hvi, "interrupt", []string{helperOutEnv + "=" + out}, foregroundCreationFlags(false))
	waitFile(t, out, "waiting", 20*time.Second)

	shared := &store.InstanceState{PID: pid, CmdLine: []string{hvi}, StartTime: before}
	if err := requestRunStop(shared, time.Now().Add(10*time.Second)); err == nil {
		t.Fatal("the event was sent to an hvi the record says leads no group")
	}
	own := &store.InstanceState{PID: pid, CmdLine: []string{hvi}, StartTime: before, VMMGroupLeader: true}
	if err := requestRunStop(own, time.Now().Add(10*time.Second)); err != nil {
		t.Fatal(err)
	}
	waitFile(t, out, "interrupted", 15*time.Second)
}

// A Ctrl-C while `hull run -d --wait-ip` waits for the guest's address ends
// the wait and leaves the VM running: the user asked for one that outlives
// the command. The record says the detached hvi leads its own group.
func TestDetachedRunInterruptedWhileWaitingKeepsTheVM(t *testing.T) {
	hvi := hviCopy(t)
	// The spawned hvi inherits this environment and runs as a sleeping
	// stand-in.
	t.Setenv(helperEnv, "sleep")

	s, err := store.New(shortDir(t))
	if err != nil {
		t.Fatal(err)
	}
	const instance = "detached"
	dir, err := s.CreateInstance(instance)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if job, err := openJob(jobObjectName(s.RootDir(), instance)); err == nil {
			_ = terminateJob(job, 1)
			_ = windows.CloseHandle(job)
		}
	})

	// A gateway API that takes the connection and never answers keeps
	// --wait-ip waiting until the interrupt.
	gwSock := filepath.Join(shortDir(t), "gw.sock")
	l, err := net.Listen("unix", gatewayAPISock(gwSock))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		var held []net.Conn
		for {
			c, err := l.Accept()
			if err != nil {
				for _, c := range held {
					_ = c.Close()
				}
				return
			}
			held = append(held, c)
		}
	}()

	state := &store.InstanceState{ID: instance, LogFile: filepath.Join(dir, "console.log"), Backend: "hvi"}
	var (
		started bool
		runErr  error
	)
	cmd := &cli.Command{
		Name: "run",
		Flags: []cli.Flag{
			&cli.IntFlag{Name: "stop-grace", Value: 10},
			&cli.BoolFlag{Name: "wait-ip"},
			&cli.StringFlag{Name: "gateway-sock"},
			&cli.StringFlag{Name: "gateway-cidr"},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			started, runErr = launchVMM(ctx, cmd, s, state, []string{hvi}, true)
			return nil
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(1500*time.Millisecond, cancel)
	begin := time.Now()
	if err := cmd.Run(ctx, []string{"run", "--wait-ip", "--gateway-sock", gwSock,
		"--gateway-cidr", "10.87.0.10/24"}); err != nil {
		t.Fatal(err)
	}
	if !started || runErr != nil {
		t.Fatalf("launchVMM = %v, %v; want started with no error", started, runErr)
	}
	// The old path waited stop-grace+5 s and then ended the job.
	if took := time.Since(begin); took > 8*time.Second {
		t.Errorf("the interrupted run took %v to return", took)
	}
	rec, err := s.GetInstance(instance)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Status != "running" || rec.PID <= 0 || !rec.VMMGroupLeader {
		t.Fatalf("record: status %s, pid %d, group leader %v; want running, a pid and true",
			rec.Status, rec.PID, rec.VMMGroupLeader)
	}
	if waitForExit(rec.PID, 2*time.Second) {
		t.Fatal("the detached VM was ended by the interrupt")
	}
	if _, err := os.Stat(state.LogFile); err != nil {
		t.Fatalf("the detached run has no log: %v", err)
	}
}
