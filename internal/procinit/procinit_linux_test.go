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

//go:build linux

package procinit

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// procStat returns the state and the parent pid of pid from
// /proc/<pid>/stat.
func procStat(pid int) (state string, ppid int, err error) {
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return "", 0, err
	}
	// comm is in parentheses and may hold spaces, so the fields start after
	// the last ')'.
	fields := strings.Fields(string(b[bytes.LastIndexByte(b, ')')+1:]))
	if len(fields) < 2 {
		return "", 0, os.ErrInvalid
	}
	ppid, err = strconv.Atoi(fields[1])
	return fields[0], ppid, err
}

// zombiesOf returns the pids of the zombies whose parent is ppid.
func zombiesOf(t *testing.T, ppid int) []int {
	t.Helper()
	entries, err := os.ReadDir("/proc")
	if err != nil {
		t.Fatal(err)
	}
	var out []int
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		state, parent, err := procStat(pid)
		if err == nil && state == "Z" && parent == ppid {
			out = append(out, pid)
		}
	}
	return out
}

// The init is not PID 1 here, so this also proves it became a subreaper:
// without that, the orphan's parent would be the host's reaper. The
// command stays up until the test releases it, so the orphan is reaped by
// the init's SIGCHLD loop and not by its exit.
func TestInitReapsDoubleForkedOrphan(t *testing.T) {
	dir := t.TempDir()
	orphanPID := filepath.Join(dir, "orphan.pid")
	orphanGo := filepath.Join(dir, "orphan.go")
	cmdGo := filepath.Join(dir, "cmd.go")
	orphan := `echo $$ > "$HULL_TEST_ORPHAN_PID.tmp"; mv "$HULL_TEST_ORPHAN_PID.tmp" "$HULL_TEST_ORPHAN_PID"
while [ ! -e "$HULL_TEST_ORPHAN_GO" ]; do sleep 0.02; done`
	command := `( /bin/sh -c "$HULL_TEST_ORPHAN" & )
while [ ! -e "$HULL_TEST_CMD_GO" ]; do sleep 0.02; done
exit 3`
	cmd := initCommand(t, "--", "/bin/sh", "-c", command)
	cmd.Env = append(cmd.Env,
		"HULL_TEST_ORPHAN="+orphan,
		"HULL_TEST_ORPHAN_PID="+orphanPID,
		"HULL_TEST_ORPHAN_GO="+orphanGo,
		"HULL_TEST_CMD_GO="+cmdGo)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	initPID := cmd.Process.Pid
	defer func() {
		touch(t, orphanGo)
		touch(t, cmdGo)
		if got := waitTimeout(t, cmd, 10*time.Second); got != 3 {
			t.Errorf("status %d, want 3", got)
		}
	}()

	waitForFile(t, orphanPID)
	b, err := os.ReadFile(orphanPID)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, ppid, err := procStat(pid)
		if err != nil {
			t.Fatalf("orphan %d: %v", pid, err)
		}
		if ppid == initPID {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("orphan %d has parent %d, want the init %d", pid, ppid, initPID)
		}
		time.Sleep(10 * time.Millisecond)
	}

	touch(t, orphanGo)
	time.Sleep(time.Second)
	if z := zombiesOf(t, initPID); len(z) > 0 {
		t.Fatalf("zombies left under the init %d: %v", initPID, z)
	}
	if _, err := os.Stat(filepath.Join("/proc", strconv.Itoa(pid))); !os.IsNotExist(err) {
		t.Fatalf("orphan %d still in /proc: %v", pid, err)
	}
}
