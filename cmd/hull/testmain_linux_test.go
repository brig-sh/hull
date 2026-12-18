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

package main

import (
	"fmt"
	"os"
	"testing"

	"github.com/brig-sh/hull/internal/procinit"
)

// probeCommandName makes this test binary print probe-ok, its effective uid
// and its uid_map, and exit 0. The live tests run it inside a container, as
// the command or as an --exec-host binary, to read who it runs as.
const probeCommandName = "__probe"

func TestMain(m *testing.M) {
	// The live tests run this binary as hull's init, which inherits its
	// command's environment. An environment check here must therefore come
	// after the argument check.
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case procinit.CommandName:
			os.Exit(procinit.Main(os.Args[2:]))
		case probeCommandName:
			os.Exit(probe())
		}
	}
	os.Exit(m.Run())
}

// probe prints what probeCommandName names and returns the exit status.
func probe() int {
	fmt.Println("probe-ok")
	fmt.Printf("euid %d\n", os.Geteuid())
	uidMap, err := os.ReadFile("/proc/self/uid_map")
	if err != nil {
		fmt.Fprintf(os.Stderr, "uid_map: %v\n", err)
		return 1
	}
	fmt.Print(string(uidMap))
	return 0
}
