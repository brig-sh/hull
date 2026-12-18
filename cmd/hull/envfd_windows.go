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

// resolveEnvFds fails on Windows when any --env-fd is given. The channel is a
// descriptor the caller leaves open across the exec, and a Windows process
// inherits handles, not descriptors, so there is nothing to read the records
// from yet. No --env-fd at all is not an error.
func resolveEnvFds(fds []string) ([]string, error) {
	if len(fds) == 0 {
		return nil, nil
	}
	return nil, errNotPorted("--env-fd")
}
