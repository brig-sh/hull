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

//go:build !linux

package main

import "github.com/urfave/cli/v3"

// processUsernsCapability reports false: user namespaces are Linux's.
func processUsernsCapability() bool { return false }

// processProxyCapability reports whether a process instance of run joins a
// gateway as a proxy member. initOK is the processInit capability: on macOS
// hull's init holds the member, so a hull that cannot be the init refuses
// every --gateway-sock run (resolveProcessInit). On Windows initOK is always
// true.
func processProxyCapability(run *cli.Command, initOK bool) bool {
	return initOK && hasFlag(run, "gateway-sock") && hasFlag(run, "isolation")
}
