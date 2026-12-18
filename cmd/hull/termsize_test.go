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
	"os"
	"testing"
)

// newPipe returns the write end of a pipe, standing in for a redirected
// stdout: a perfectly good file descriptor that is not a terminal.
func newPipe(t *testing.T) *os.File {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	t.Cleanup(func() { _ = r.Close(); _ = w.Close() })
	return w
}

func TestTerminalFdFromReportsNoTerminal(t *testing.T) {
	pipe := newPipe(t)

	if fd, ok := terminalFdFrom(int(pipe.Fd())); ok {
		t.Errorf("terminalFdFrom = %d, true; want no terminal for a pipe", fd)
	}
}
