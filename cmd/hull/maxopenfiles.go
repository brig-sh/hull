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

import (
	"errors"
	"fmt"

	"github.com/brig-sh/hull/internal/hypervisors"
	"github.com/urfave/cli/v3"
)

func maxOpenFilesFlag() cli.Flag {
	return &cli.Uint64Flag{
		Name: "max-open-files",
		Usage: "the most files hvi may hold open on the host for this guest, " +
			"including the files the guest holds open in shared directories. hvi only",
		DefaultText: "hvi's, 16384",
	}
}

// maxOpenFilesOption returns --max-open-files, or 0 when it is not set.
//
// hvi checks the value against what the VM needs, which depends on its disks
// and exports, so hull only refuses 0: it is the value of "not set".
func maxOpenFilesOption(cmd *cli.Command) (uint64, error) {
	if !cmd.IsSet("max-open-files") {
		return 0, nil
	}
	n := cmd.Uint64("max-open-files")
	if n == 0 {
		return 0, errors.New("--max-open-files must be above 0")
	}
	return n, nil
}

// checkMaxOpenFiles refuses --max-open-files on a backend other than hvi.
func checkMaxOpenFiles(vmm hypervisors.VmmType, maxOpenFiles uint64) error {
	if maxOpenFiles != 0 && vmm != hypervisors.HviVmm {
		return fmt.Errorf("--max-open-files applies to the hvi backend only (got %q)", vmm)
	}
	return nil
}
