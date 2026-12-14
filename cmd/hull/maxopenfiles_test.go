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
	"context"
	"strings"
	"testing"

	"github.com/brig-sh/hull/internal/hypervisors"
	"github.com/urfave/cli/v3"
)

func TestMaxOpenFilesOption(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		want    uint64
		wantErr string
	}{
		{nil, 0, ""},
		{[]string{"--max-open-files", "65536"}, 65536, ""},
		// hvi checks the floor, which depends on the VM.
		{[]string{"--max-open-files", "1"}, 1, ""},
		{[]string{"--max-open-files", "0"}, 0, "above 0"},
	} {
		var got uint64
		var err error
		cmd := &cli.Command{
			Name:  "run",
			Flags: []cli.Flag{maxOpenFilesFlag()},
			Action: func(_ context.Context, cmd *cli.Command) error {
				got, err = maxOpenFilesOption(cmd)
				return nil
			},
		}
		if runErr := cmd.Run(context.Background(), append([]string{"run"}, tc.args...)); runErr != nil {
			t.Fatalf("%v: %v", tc.args, runErr)
		}
		switch {
		case tc.wantErr == "" && err != nil:
			t.Errorf("maxOpenFilesOption(%v) = %v, want %d", tc.args, err, tc.want)
		case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
			t.Errorf("maxOpenFilesOption(%v) = %d, %v, want an error with %q", tc.args, got, err, tc.wantErr)
		case got != tc.want:
			t.Errorf("maxOpenFilesOption(%v) = %d, want %d", tc.args, got, tc.want)
		}
	}
}

func TestCheckMaxOpenFiles(t *testing.T) {
	if err := checkMaxOpenFiles(hypervisors.VzVmm, 0); err != nil {
		t.Errorf("unset on vz: %v", err)
	}
	if err := checkMaxOpenFiles(hypervisors.HviVmm, 65536); err != nil {
		t.Errorf("hvi: %v", err)
	}
	err := checkMaxOpenFiles(hypervisors.VzVmm, 65536)
	if err == nil || !strings.Contains(err.Error(), "hvi backend only") {
		t.Errorf("vz: %v, want a refusal", err)
	}
}
