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

package containerd

import (
	"context"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/client"
)

// fakeStatusTask is a task that reports Running until stop is set.
type fakeStatusTask struct {
	stopped atomic.Bool
	exit    uint32
}

func (f *fakeStatusTask) Status(context.Context) (client.Status, error) {
	if f.stopped.Load() {
		return client.Status{Status: client.Stopped, ExitStatus: f.exit}, nil
	}
	return client.Status{Status: client.Running}, nil
}

// writeStatus writes line to the FIFO at path as the init does.
func writeStatus(t *testing.T, path, line string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Errorf("open the status FIFO: %v", err)
		return
	}
	defer func() { _ = f.Close() }()
	if _, err := f.WriteString(line); err != nil {
		t.Errorf("write the status: %v", err)
	}
}

func TestInitStatusFIFO(t *testing.T) {
	dir := t.TempDir()
	s, err := openInitStatus(dir)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(s.path())
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeNamedPipe == 0 || fi.Mode().Perm() != 0o622 {
		t.Errorf("status FIFO mode = %v, want a named pipe, 0622", fi.Mode())
	}
	s.close()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("close left %v in %s", entries, dir)
	}
}

// The run waits for the init's line: started passes, a failure fails with the
// init's reason, and a task that stops without a line, or no line in time,
// fails too.
func TestInitStatusWait(t *testing.T) {
	for _, tc := range []struct {
		name  string
		line  string
		stop  bool
		delay time.Duration
		want  string
	}{
		{name: "started", line: "started\n"},
		{name: "started late", line: "started\n", delay: 300 * time.Millisecond},
		{name: "command not found", line: "failed nosuchcmd: command not found\n",
			want: "the command did not start: nosuchcmd: command not found"},
		{name: "failed, then stopped", line: "failed fork/exec /x: permission denied\n", stop: true,
			want: "the command did not start: fork/exec /x: permission denied"},
		{name: "stopped without a line", stop: true,
			want: "hull's init exited with status 125 before it started the command"},
		{name: "no line in time", want: "did not report the command started within"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := openInitStatus(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer s.close()
			task := &fakeStatusTask{exit: 125}
			go func() {
				time.Sleep(tc.delay)
				if tc.line != "" {
					writeStatus(t, s.path(), tc.line)
				}
				if tc.stop {
					task.stopped.Store(true)
				}
			}()
			err = s.wait(context.Background(), task, time.Second)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("wait = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("wait = %v, want %q", err, tc.want)
			}
		})
	}
}
