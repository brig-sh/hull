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
	"io"
	"os"
	"os/signal"
	"syscall"
)

// forwardExecSignals passes SIGINT and SIGTERM to the guest, by their
// numbers, for the rest of the process's life. exec uses it when no raw
// terminal is turning the keys into bytes.
func forwardExecSignals(send func(sig int)) {
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		for sig := range sigs {
			if s, ok := sig.(syscall.Signal); ok {
				send(int(s))
			}
		}
	}()
}

// execStdin is what exec reads the user's input from. A terminal in raw
// mode and one that is not are both read as they are.
func execStdin(bool) io.Reader { return os.Stdin }

// catchTTYInterrupt does nothing here: raw mode clears ISIG, so no key
// raises a signal, and SIGTERM keeps its default.
func catchTTYInterrupt(*termState) {}
