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

import "golang.org/x/sys/windows"

// unixSocketPathMax is the longest AF_UNIX socket path Windows binds: the
// sun_path array of afunix.h, 108 bytes, less its terminating NUL.
const unixSocketPathMax = len(windows.RawSockaddrUnix{}.Path) - 1

// probeSocketPath is an absolute socket path for the capability probe, which
// parses it and never creates it.
const probeSocketPath = `C:\divert.sock`
