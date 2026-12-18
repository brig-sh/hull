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
	"fmt"
	"io"
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// maxEnvFdBytes caps what one --env-fd descriptor may carry. Linux limits a
// single environment string to 128 KiB and the whole of argv plus envp to a
// few MiB, so a guest could not take more than this anyway.
const maxEnvFdBytes = 1 << 20

// resolveEnvFds reads the guest environment records from each descriptor named
// by --env-fd and returns them as KEY=VALUE strings. It never reads hull's own
// environment: that is the whole point of the channel.
//
// Each descriptor is validated and duplicated the way --shared-dir-fd is: a
// number of 3 or above (0, 1 and 2 are the standard streams), and dup rather
// than os.NewFile so a number the process does not hold fails here with EBADF
// instead of surfacing later, and so hull never closes a descriptor it did not
// own. Once read, the caller's descriptor gets FD_CLOEXEC back, so the VMM and
// every other child hull starts does not inherit it.
func resolveEnvFds(fds []string) ([]string, error) {
	var out []string
	for _, spec := range fds {
		fd, err := strconv.Atoi(spec)
		if err != nil || fd < 3 {
			return nil, fmt.Errorf("invalid --env-fd %q: not a descriptor number of 3 or above", spec)
		}
		dup, err := unix.Dup(fd)
		if err != nil {
			return nil, fmt.Errorf("--env-fd %q: %d is not a descriptor this process holds "+
				"(the caller must clear FD_CLOEXEC on it): %w", spec, fd, err)
		}
		unix.CloseOnExec(dup)
		unix.CloseOnExec(fd)
		f := os.NewFile(uintptr(dup), fmt.Sprintf("env-fd %d", fd))
		data, err := io.ReadAll(io.LimitReader(f, maxEnvFdBytes+1))
		_ = f.Close()
		if err != nil {
			return nil, fmt.Errorf("--env-fd %q: %w", spec, err)
		}
		if len(data) > maxEnvFdBytes {
			return nil, fmt.Errorf("--env-fd %q: more than %d bytes", spec, maxEnvFdBytes)
		}
		records, err := parseEnvRecords(data)
		if err != nil {
			return nil, fmt.Errorf("--env-fd %q: %w", spec, err)
		}
		out = append(out, records...)
	}
	return out, nil
}
