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

import "github.com/urfave/cli/v3"

// processInitCapability reports whether this hull can run as a process
// instance's init: its binary lies outside every root the sandbox closes for
// the store root's --store-dir names (resolveProcessInit). A hull under the
// home, /Volumes or the store cannot, and a run that needs its init fails.
func processInitCapability(root *cli.Command) bool {
	storeDir := root.String("store-dir")
	if storeDir == "" {
		storeDir = defaultStoreDir()
	}
	_, _, holder, err := initBinaryRoots(storeDir)
	return err == nil && holder < 0
}
