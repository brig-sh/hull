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

// Package hostproc reads the host's process table and stops a process tree,
// for the process instances hull runs on macOS.
//
// A pid alone names a process only until the kernel hands the number to
// another one, so the package pairs every pid with the process's kernel start
// time and acts on a pid only while that pair still holds. Which processes
// are an instance's the kernel tells through the sandbox they run in
// (SandboxMark), which no process can leave or change. On Linux a process
// instance is a container, which containerd stops, so the package is empty
// there.
package hostproc
