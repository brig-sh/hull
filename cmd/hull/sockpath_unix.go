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

//go:build darwin || linux

package main

import (
	"golang.org/x/sys/unix"
)

// unixSocketPathMax is the longest unix socket path the kernel binds: the
// sun_path array less its terminating NUL, 103 bytes on macOS and 107 on
// Linux. Longer paths fail deep inside the VMM ("path must be shorter than
// SUN_LEN") after the instance has been staged, so hull checks up front.
const unixSocketPathMax = len(unix.RawSockaddrUnix{}.Path) - 1

// probeSocketPath is an absolute socket path for the capability probe, which
// parses it and never creates it.
const probeSocketPath = "/divert.sock"
