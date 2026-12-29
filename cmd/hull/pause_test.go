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

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/brig-sh/hull/pkg/store"
)

const fakePID = 4242

// fakeVMM stands in for the VMM process. It records every signal it is sent.
type fakeVMM struct {
	alive     bool
	isStopped bool
	stranger  bool  // the pid belongs to something else
	deaf      bool  // SIGSTOP and SIGCONT change nothing
	readErr   error // what stopped returns
	signals   []syscall.Signal
	onSignal  func() // runs after a signal has taken effect
}

func (f *fakeVMM) isVMM(int, *store.InstanceState) bool { return f.alive && !f.stranger }

func (f *fakeVMM) signal(_ int, sig syscall.Signal) error {
	f.signals = append(f.signals, sig)
	switch {
	case sig == syscall.SIGKILL:
		f.alive = false
	case f.deaf:
	case sig == syscall.SIGSTOP:
		f.isStopped = true
	case sig == syscall.SIGCONT:
		f.isStopped = false
	}
	if f.onSignal != nil {
		f.onSignal()
	}
	return nil
}

func (f *fakeVMM) stopped(int) (bool, error) {
	if f.readErr != nil {
		return false, f.readErr
	}
	if !f.alive {
		return false, errors.New("no such process")
	}
	return f.isStopped, nil
}

func (f *fakeVMM) waitExit(int, time.Duration) bool { return !f.alive }

func hviRecord(paused bool) *store.InstanceState {
	return &store.InstanceState{ID: "web", Status: "running", PID: fakePID, Backend: "hvi", Paused: paused}
}

func savedRecord(t *testing.T, s *store.Store) *store.InstanceState {
	t.Helper()
	state, err := s.GetInstance("web")
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func TestPauseAndResume(t *testing.T) {
	s := pauseStore(t, hviRecord(false))
	proc := &fakeVMM{alive: true}

	// The second of each pair is a no-op: it signals nothing.
	for _, step := range []struct {
		pause bool
		want  []syscall.Signal
	}{
		{true, []syscall.Signal{syscall.SIGSTOP}},
		{true, []syscall.Signal{syscall.SIGSTOP}},
		{false, []syscall.Signal{syscall.SIGSTOP, syscall.SIGCONT}},
		{false, []syscall.Signal{syscall.SIGSTOP, syscall.SIGCONT}},
	} {
		if err := setPaused(s, proc, "web", step.pause, time.Second); err != nil {
			t.Fatalf("pause=%v: %v", step.pause, err)
		}
		if !slices.Equal(proc.signals, step.want) {
			t.Fatalf("pause=%v: signals %v, want %v", step.pause, proc.signals, step.want)
		}
		got := savedRecord(t, s)
		if got.Paused != step.pause || got.Status != "running" || got.PID != fakePID {
			t.Fatalf("pause=%v: record %+v", step.pause, got)
		}
	}
}

// Something else continued or stopped the VMM. The next command corrects the
// record from what it reads.
func TestPauseAndResumeCorrectTheRecord(t *testing.T) {
	for name, tc := range map[string]struct {
		recorded, stopped, pause bool
		signals                  []syscall.Signal
	}{
		"pause a continued one":    {recorded: true, pause: true, signals: []syscall.Signal{syscall.SIGSTOP}},
		"resume a continued one":   {recorded: true},
		"pause a stopped one":      {stopped: true, pause: true},
		"resume an unrecorded one": {stopped: true, signals: []syscall.Signal{syscall.SIGCONT}},
	} {
		t.Run(name, func(t *testing.T) {
			s := pauseStore(t, hviRecord(tc.recorded))
			proc := &fakeVMM{alive: true, isStopped: tc.stopped}
			if err := setPaused(s, proc, "web", tc.pause, time.Second); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(proc.signals, tc.signals) {
				t.Errorf("signals %v, want %v", proc.signals, tc.signals)
			}
			if got := savedRecord(t, s).Paused; got != tc.pause {
				t.Errorf("Paused = %v, want %v", got, tc.pause)
			}
		})
	}
}

func TestPauseNotConfirmedLeavesAnHonestRecord(t *testing.T) {
	for _, pause := range []bool{true, false} {
		want := "resume not confirmed"
		if pause {
			want = "pause not confirmed"
		}
		// The record starts out claiming the state that is asked for, and
		// the process never gets there.
		s := pauseStore(t, hviRecord(pause))
		proc := &fakeVMM{alive: true, isStopped: !pause, deaf: true}
		err := setPaused(s, proc, "web", pause, 50*time.Millisecond)
		want += `; the VMM may be stopped, and "hull resume web" continues it`
		if err == nil || err.Error() != want {
			t.Fatalf("error %v, want %q", err, want)
		}
		if got := savedRecord(t, s).Paused; got == pause {
			t.Errorf("Paused = %v, but the process reads stopped = %v", got, !pause)
		}
	}
}

// A failure after SIGSTOP leaves the VMM stopped: the error says how to
// continue it, and nothing sends SIGCONT.
func TestPauseThatFailsAfterSIGSTOPNamesResume(t *testing.T) {
	for name, broken := range map[string]func(*testing.T, *store.Store, *fakeVMM){
		"read-back fails": func(_ *testing.T, _ *store.Store, p *fakeVMM) {
			p.readErr = errors.New("ps failed")
		},
		"record write fails": func(t *testing.T, s *store.Store, _ *fakeVMM) {
			if err := os.Chmod(s.InstanceDir("web"), 0o500); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			if name == "record write fails" && os.Geteuid() == 0 {
				t.Skip("root writes into a read-only directory")
			}
			s := pauseStore(t, hviRecord(false))
			t.Cleanup(func() { _ = os.Chmod(s.InstanceDir("web"), 0o700) })
			proc := &fakeVMM{alive: true}
			proc.onSignal = func() { broken(t, s, proc) }
			err := setPaused(s, proc, "web", true, 50*time.Millisecond)
			if err == nil || !strings.Contains(err.Error(), `"hull resume web" continues it`) ||
				!strings.Contains(err.Error(), "may be stopped") {
				t.Fatalf("error %v", err)
			}
			if !slices.Equal(proc.signals, []syscall.Signal{syscall.SIGSTOP}) {
				t.Errorf("signals %v, want only SIGSTOP", proc.signals)
			}
			if savedRecord(t, s).Paused {
				t.Error("the record says paused without a confirmed write")
			}
		})
	}
}

func TestPauseSignalsNothingItCannotVerify(t *testing.T) {
	for name, tc := range map[string]struct {
		proc fakeVMM
		want string
	}{
		"recycled pid":  {fakeVMM{alive: true, stranger: true}, "instance web is not running (status: stopped)"},
		"dead VMM":      {fakeVMM{}, "instance web is not running (status: stopped)"},
		"no state read": {fakeVMM{alive: true, readErr: errors.New("ps failed")}, "pause not confirmed: ps failed"},
	} {
		t.Run(name, func(t *testing.T) {
			s := pauseStore(t, hviRecord(false))
			err := setPaused(s, &tc.proc, "web", true, time.Second)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("error %v, want %q", err, tc.want)
			}
			if len(tc.proc.signals) != 0 || savedRecord(t, s).Paused {
				t.Fatalf("signals %v, Paused %v", tc.proc.signals, savedRecord(t, s).Paused)
			}
		})
	}
}

func TestPauseOfAStoppedOrUnknownInstance(t *testing.T) {
	s := pauseStore(t, &store.InstanceState{ID: "web", Status: "stopped", Backend: "vz"})
	proc := &fakeVMM{alive: true}
	for _, pause := range []bool{true, false} {
		err := setPaused(s, proc, "web", pause, time.Second)
		if err == nil || err.Error() != "instance web is not running (status: stopped)" {
			t.Errorf("stopped: %v", err)
		}
		err = setPaused(s, proc, "nope", pause, time.Second)
		if err == nil || err.Error() != "instance not found: nope" {
			t.Errorf("unknown: %v", err)
		}
	}
	if len(proc.signals) != 0 {
		t.Errorf("signals %v", proc.signals)
	}
}

func TestPauseUnsupportedBackend(t *testing.T) {
	for _, backend := range []string{"vz", "qemu", ""} {
		for _, pause := range []bool{true, false} {
			record := hviRecord(false)
			record.Backend = backend
			s := pauseStore(t, record)
			before, err := os.ReadFile(s.InstanceDir("web") + "/state.json")
			if err != nil {
				t.Fatal(err)
			}
			proc := &fakeVMM{alive: true}
			code, line := exitStatus(setPaused(s, proc, "web", pause, time.Second))
			if code != 7 || line != "unsupported: backend_no_pause" {
				t.Errorf("%q: exit %d %q", backend, code, line)
			}
			after, err := os.ReadFile(s.InstanceDir("web") + "/state.json")
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, after) || len(proc.signals) != 0 {
				t.Errorf("%q: something changed; signals %v", backend, proc.signals)
			}
		}
	}
}

func TestExitStatusOfAnOrdinaryError(t *testing.T) {
	code, line := exitStatus(errors.New("boom"))
	if code != 1 || line != "error: boom" {
		t.Fatalf("exit %d %q", code, line)
	}
}

// A backend hull cannot resume is still refused when its VMM is stopped, with
// the command that does continue it and not a pointer at hull resume.
func TestGuardNamesKillContForABackendHullCannotResume(t *testing.T) {
	for name, proc := range map[string]fakeVMM{
		"stopped":          {alive: true, isStopped: true},
		"unreadable state": {alive: true, readErr: errors.New("ps failed")},
	} {
		t.Run(name, func(t *testing.T) {
			rec := hviRecord(false)
			rec.Backend = "vz"
			err := requireNotPaused(&proc, rec)
			if err == nil || errors.Is(err, errPaused) {
				t.Fatalf("error %v, want a refusal that is not the resume hint", err)
			}
			for _, want := range []string{fmt.Sprintf("kill -CONT %d", rec.PID), "or its state cannot be read"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not say %q", err, want)
				}
			}
			if len(proc.signals) != 0 {
				t.Errorf("signals %v", proc.signals)
			}
		})
	}
}

func TestGuardsRefuseAPausedInstance(t *testing.T) {
	for name, tc := range map[string]struct {
		recorded bool
		proc     fakeVMM
		refused  bool
	}{
		"paused":                {true, fakeVMM{alive: true, isStopped: true}, true},
		"recorded, continued":   {true, fakeVMM{alive: true}, true},
		"stopped, not recorded": {false, fakeVMM{alive: true, isStopped: true}, true},
		"unreadable state":      {false, fakeVMM{alive: true, readErr: errors.New("ps failed")}, true},
		"running":               {false, fakeVMM{alive: true}, false},
		"not our pid":           {false, fakeVMM{alive: true, stranger: true, isStopped: true}, false},
	} {
		t.Run(name, func(t *testing.T) {
			err := requireNotPaused(&tc.proc, hviRecord(tc.recorded))
			if tc.refused && (err == nil || err.Error() != "instance is paused: resume it first") {
				t.Errorf("error %v, want a refusal", err)
			}
			if !tc.refused && err != nil {
				t.Errorf("refused: %v", err)
			}
			if len(tc.proc.signals) != 0 {
				t.Errorf("signals %v", tc.proc.signals)
			}
		})
	}
}

// stop takes the graceful path only for a VMM that reads as running.
func TestStopGoesByTheProcessState(t *testing.T) {
	for name, tc := range map[string]struct {
		recorded bool
		proc     fakeVMM
		kill     bool
	}{
		"stopped, not recorded": {false, fakeVMM{alive: true, isStopped: true}, true},
		"unreadable, recorded":  {true, fakeVMM{alive: true, readErr: errors.New("ps failed")}, true},
		"unreadable":            {false, fakeVMM{alive: true, readErr: errors.New("ps failed")}, true},
		"recorded, continued":   {true, fakeVMM{alive: true}, false},
		"running":               {false, fakeVMM{alive: true}, false},
	} {
		t.Run(name, func(t *testing.T) {
			killed, err := killIfPaused(&tc.proc, hviRecord(tc.recorded))
			if err != nil || killed != tc.kill {
				t.Fatalf("killed %v, error %v, want killed %v", killed, err, tc.kill)
			}
			var want []syscall.Signal
			if tc.kill {
				want = []syscall.Signal{syscall.SIGKILL}
			}
			if !slices.Equal(tc.proc.signals, want) {
				t.Errorf("signals %v, want %v", tc.proc.signals, want)
			}
		})
	}
}

// stop and rm --force kill a paused VMM and never continue it.
func TestEndingAPausedVMMNeverContinuesIt(t *testing.T) {
	for name, end := range map[string]func(vmmProcess) error{
		"stop": func(p vmmProcess) error {
			paused, err := killIfPaused(p, hviRecord(true))
			if !paused {
				return errors.New("not treated as paused")
			}
			return err
		},
		"rm --force": func(p vmmProcess) error { return forceKillVMM(p, "web", fakePID) },
	} {
		t.Run(name, func(t *testing.T) {
			proc := &fakeVMM{alive: true, isStopped: true}
			if err := end(proc); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(proc.signals, []syscall.Signal{syscall.SIGKILL}) {
				t.Fatalf("signals %v, want only SIGKILL", proc.signals)
			}
		})
	}
}

func TestPsAndPause(t *testing.T) {
	for name, tc := range map[string]struct {
		proc         fakeVMM
		recorded     bool
		status       string // the ps column
		recordStatus string
		recordPaused bool
		readsPaused  bool
	}{
		"paused":                {fakeVMM{alive: true, isStopped: true}, true, "paused", "running", true, true},
		"stopped, not recorded": {fakeVMM{alive: true, isStopped: true}, false, "paused", "running", false, true},
		"continued":             {fakeVMM{alive: true}, true, "running", "running", true, false},
		"unreadable state":      {fakeVMM{alive: true, readErr: errors.New("ps failed")}, false, "paused", "running", false, true},
		"dead while paused":     {fakeVMM{}, true, "stopped", "stopped", false, false},
	} {
		t.Run(name, func(t *testing.T) {
			s := pauseStore(t, hviRecord(tc.recorded))
			instances, err := s.ListInstances()
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			if err := writeInstanceTable(&out, reconcileInstances(s, &tc.proc, instances)); err != nil {
				t.Fatal(err)
			}
			rows := strings.Split(strings.TrimSpace(out.String()), "\n")
			if fields := strings.Fields(rows[len(rows)-1]); fields[1] != tc.status {
				t.Errorf("row %q, want status %q", rows[len(rows)-1], tc.status)
			}
			got := savedRecord(t, s)
			if got.Status != tc.recordStatus || got.Paused != tc.recordPaused {
				t.Errorf("record status %q paused %v", got.Status, got.Paused)
			}
			if readsPaused(&tc.proc, got) != tc.readsPaused {
				t.Errorf("readsPaused = %v", !tc.readsPaused)
			}
			if len(tc.proc.signals) != 0 {
				t.Errorf("ps sent %v", tc.proc.signals)
			}
		})
	}
}

// The JSON has to say "paused": false, not leave the key out.
func TestRecordJSONAlwaysCarriesPaused(t *testing.T) {
	blob, err := json.Marshal(hviRecord(false))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(blob), `"paused":false`) {
		t.Fatalf("record: %s", blob)
	}
}

func TestPauseCapability(t *testing.T) {
	got := capabilitiesOf(newApp()).Pause
	if got == nil || got.HVI != (runtime.GOOS == "darwin") {
		t.Fatalf("pause capability %+v on %s", got, runtime.GOOS)
	}
	if capabilitiesOf(&cli.Command{Name: "hull"}).Pause != nil {
		t.Fatal("a binary with no pause command reported the capability")
	}
}

func TestPauseCommandsAreRegistered(t *testing.T) {
	app := newApp()
	for _, name := range []string{"pause", "resume"} {
		if app.Command(name) == nil {
			t.Errorf("no %s command", name)
		}
	}
	if runtime.GOOS != "linux" {
		return
	}
	for _, name := range []string{"pause", "resume"} {
		code, line := exitStatus(newApp().Run(context.Background(), []string{"hull", name, "web"}))
		if code != 7 || line != "unsupported: shim_no_pause" {
			t.Errorf("%s: exit %d %q", name, code, line)
		}
	}
}

// pauseStore is a store holding one instance record.
func pauseStore(t *testing.T, state *store.InstanceState) *store.Store {
	t.Helper()
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateInstance(state.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveInstance(state); err != nil {
		t.Fatal(err)
	}
	return s
}
