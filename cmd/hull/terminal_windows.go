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

import "golang.org/x/term"

// isTerminal reports whether fd, a handle as os.File.Fd returns it on
// Windows, is a console. x/term asks GetConsoleMode, which fails for a
// pipe, a file or NUL.
func isTerminal(fd int) bool {
	return term.IsTerminal(fd)
}
