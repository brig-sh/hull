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

// Measuring and following a console's window size is not ported to
// Windows yet. The port reads the size with GetConsoleScreenBufferInfo and
// polls it for changes, since a Windows console sends no SIGWINCH. Only an
// exec session with a terminal asks for it, and hull exec is not ported
// either, so nothing reaches this; if something does, it stops with the
// reason rather than size a guest terminal from a guess.
func terminalSize(int) (rows, cols uint16) {
	panicNotPorted("measuring the console window size")
	return fallbackRows, fallbackCols
}
