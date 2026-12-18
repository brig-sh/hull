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
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/brig-sh/hull/pkg/store"
)

// runningRecord saves a running instance whose record names pid, the
// command line and the start time given.
func runningRecord(t *testing.T, s *store.Store, id string, pid int, cmdline []string, started time.Time) {
	t.Helper()
	if _, err := s.CreateInstance(id); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveInstance(&store.InstanceState{
		ID: id, Status: "running", PID: pid, CmdLine: cmdline, StartTime: started,
	}); err != nil {
		t.Fatal(err)
	}
}

// rm --force identifies the VMM by what the record says, not by the image
// name alone. A live hvi.exe whose pid the record names, but which was
// created long after the record or runs another image, is some other
// instance's VMM on a reused pid: it is left running and the record is
// removed.
func TestWindowsRmForceLeavesAnHviThatIsNotTheRecordedOne(t *testing.T) {
	hvi := hviCopy(t)
	pid, _ := startHelper(t, hvi, "sleep", nil, 0)
	s, err := store.New(filepath.Join(t.TempDir(), "store"))
	if err != nil {
		t.Fatal(err)
	}

	// The record was written an hour before this process was created.
	runningRecord(t, s, "stale-time", pid, []string{hvi}, time.Now().Add(-time.Hour))
	if err := removeInstanceIn(s, "stale-time", true); err != nil {
		t.Fatal(err)
	}
	if !vmmAlive(pid) {
		t.Fatal("rm --force ended an hvi.exe created long after the record")
	}

	// The record names another hvi.exe.
	other := filepath.Join(filepath.Dir(hvi), "other", "hvi.exe")
	runningRecord(t, s, "other-image", pid, []string{other}, time.Now())
	if err := removeInstanceIn(s, "other-image", true); err != nil {
		t.Fatal(err)
	}
	if !vmmAlive(pid) {
		t.Fatal("rm --force ended an hvi.exe that runs another image than the record names")
	}
	if _, err := s.GetInstance("other-image"); err == nil {
		t.Error("the record of the other-image instance is still there")
	}

	// The same hvi, with the record that describes it, is ended.
	runningRecord(t, s, "match", pid, []string{hvi}, time.Now())
	if err := removeInstanceIn(s, "match", true); err != nil {
		t.Fatal(err)
	}
	if !waitForExit(pid, 10*time.Second) {
		t.Fatal("rm --force did not end the hvi its record describes")
	}
}

// killRecordedVMM refuses what the record does not describe, and the error
// says why.
func TestWindowsKillRecordedVMMChecksTheRecord(t *testing.T) {
	hvi := hviCopy(t)
	pid, _ := startHelper(t, hvi, "sleep", nil, 0)

	old := &store.InstanceState{PID: pid, CmdLine: []string{hvi}, StartTime: time.Now().Add(-time.Hour)}
	err := killRecordedVMM(old)
	if err == nil || !strings.Contains(err.Error(), "not the hvi.exe recorded") {
		t.Fatalf("killRecordedVMM with a record an hour older than the process = %v", err)
	}
	if !vmmAlive(pid) {
		t.Fatal("killRecordedVMM ended a process the record does not describe")
	}

	// A process that is not an hvi.exe at all is refused as well.
	self, _ := os.Executable()
	notHvi, _ := startHelper(t, self, "sleep", nil, 0)
	if err := killRecordedVMM(&store.InstanceState{PID: notHvi, CmdLine: []string{self}, StartTime: time.Now()}); err == nil {
		t.Fatal("killRecordedVMM terminated a process that is not an hvi.exe")
	}
	if !vmmAlive(notHvi) {
		t.Fatal("killRecordedVMM ended a process that is not an hvi.exe")
	}

	good := &store.InstanceState{PID: pid, CmdLine: []string{hvi}, StartTime: time.Now()}
	if err := killRecordedVMM(good); err != nil {
		t.Fatal(err)
	}
	if !waitForExit(pid, 10*time.Second) {
		t.Fatal("killRecordedVMM did not end the recorded hvi")
	}
	if err := killRecordedVMM(good); err != nil {
		t.Fatalf("killRecordedVMM of a process that is gone: %v", err)
	}
}

func TestWindowsCtrlEventArgs(t *testing.T) {
	pid, rec, err := parseCtrlEventArgs([]string{"12"})
	if err != nil || pid != 12 || rec != nil {
		t.Fatalf("a pid alone = %d, %v, %v", pid, rec, err)
	}
	pid, rec, err = parseCtrlEventArgs([]string{"12", "1700000000000000000", `C:\x\hvi.exe`})
	if err != nil || pid != 12 || rec == nil || rec.CmdLine[0] != `C:\x\hvi.exe` || rec.StartTime.UnixNano() != 1700000000000000000 {
		t.Fatalf("a pid with a record = %d, %+v, %v", pid, rec, err)
	}
	for _, bad := range [][]string{nil, {"x"}, {"0"}, {"12", "1"}, {"12", "t", "i"}} {
		if _, _, err := parseCtrlEventArgs(bad); err == nil {
			t.Errorf("parseCtrlEventArgs(%q) accepted bad arguments", bad)
		}
	}
}
