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
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/containerd/containerd/v2/client"

	"github.com/brig-sh/hull/internal/procinit"
)

// InitStatusPath is where the FIFO hull's init reports its start through is
// bound in a process instance, beside the init itself.
const InitStatusPath = "/dev/.hull-init-status"

// initStatusTimeout bounds how long a run waits for hull's init to report
// that it started the command. The init runs a moment after the task starts.
const initStatusTimeout = 30 * time.Second

// initStatus is the FIFO hull's init writes its status line to: started, or
// why the command could not be executed. runc does not execute a command
// under an init, so without it a command that does not exist would start an
// instance that exits at once.
type initStatus struct {
	dir string
	r   *os.File
	w   *os.File
}

// openInitStatus makes the FIFO in a directory of its own under dir and
// opens it for reading, before the task starts. It also holds a write end,
// so a read waits for the init's line rather than ending when no writer has
// opened it yet.
//
// The FIFO is writable by everyone: the init runs as the image's user, or as
// a subordinate id in a user namespace. The directory is the caller's own,
// mode 0700, so no other host user reaches it; the instance sees the FIFO
// alone, through its bind.
func openInitStatus(dir string) (*initStatus, error) {
	tmp, err := os.MkdirTemp(dir, ".init-")
	if err != nil {
		return nil, err
	}
	s := &initStatus{dir: tmp}
	path := s.path()
	err = syscall.Mkfifo(path, 0o600)
	if err == nil {
		err = os.Chmod(path, 0o622)
	}
	if err == nil {
		s.r, err = os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	}
	if err == nil {
		s.w, err = os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0)
	}
	if err != nil {
		s.close()
		return nil, err
	}
	return s, nil
}

// path is the FIFO's host path, the source of its bind.
func (s *initStatus) path() string {
	return filepath.Join(s.dir, "status")
}

// close closes the FIFO and removes it. The bind in a running instance stays.
func (s *initStatus) close() {
	if s.r != nil {
		_ = s.r.Close()
	}
	if s.w != nil {
		_ = s.w.Close()
	}
	_ = os.RemoveAll(s.dir)
}

// statusTask is what wait asks of the task.
type statusTask interface {
	Status(ctx context.Context) (client.Status, error)
}

// wait reads the init's status line. It returns nil once the init reports
// the command started or that it idles, and an error with the init's reason
// when the command could not be executed. A task that stops before the init
// writes a line, or a line that does not come within timeout, is an error
// too.
func (s *initStatus) wait(ctx context.Context, task statusTask, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var line []byte
	buf := make([]byte, 512)
	stopped, exit := false, uint32(0)
	for {
		_ = s.r.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		n, err := s.r.Read(buf)
		line = append(line, buf[:n]...)
		if i := bytes.IndexByte(line, '\n'); i >= 0 {
			err := procinit.ParseStatus(string(line[:i]))
			if err != nil {
				return fmt.Errorf("the command did not start: %w", err)
			}
			return nil
		}
		if err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
			return fmt.Errorf("read the status of hull's init: %w", err)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// The init writes its line before it exits, so once the task has
		// stopped, one more read finds any line there is.
		if stopped && n == 0 {
			return fmt.Errorf("hull's init exited with status %d before it started the command; "+
				"hull logs has its output", exit)
		}
		st, err := task.Status(ctx)
		if err != nil {
			return fmt.Errorf("ask containerd about hull's init: %w", err)
		}
		stopped, exit = st.Status == client.Stopped, st.ExitStatus
		if time.Now().After(deadline) {
			return fmt.Errorf("hull's init did not report the command started within %s", timeout)
		}
	}
}
