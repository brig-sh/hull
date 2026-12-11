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
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/opencontainers/runtime-spec/specs-go"
	"github.com/urfave/cli/v3"
)

// TestParseUlimits tests parsing the --ulimit flag into OCI resource limits.
func TestParseUlimits(t *testing.T) {
	got, err := parseUlimits([]string{
		"nproc=4096",
		"nofile=1024:65536",
		"core=0:unlimited",
		"memlock=-1",
		"stack=8388608:67108864",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []specs.POSIXRlimit{
		{Type: "RLIMIT_CORE", Soft: 0, Hard: math.MaxUint64},
		{Type: "RLIMIT_MEMLOCK", Soft: math.MaxUint64, Hard: math.MaxUint64},
		{Type: "RLIMIT_NOFILE", Soft: 1024, Hard: 65536},
		{Type: "RLIMIT_NPROC", Soft: 4096, Hard: 4096},
		{Type: "RLIMIT_STACK", Soft: 8388608, Hard: 67108864},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("parseUlimits = %+v, want %+v", got, want)
	}

	none, err := parseUlimits(nil)
	if err != nil || len(none) != 0 {
		t.Errorf("parseUlimits(nil) = %v, %v, want no limits", none, err)
	}
}

// TestParseUlimitsRefuses tests that parseUlimits correctly refuses invalid
// --ulimit entries.
func TestParseUlimitsRefuses(t *testing.T) {
	for _, tc := range []struct {
		entries []string
		wantErr string
	}{
		{[]string{"nofile"}, "expected NAME=SOFT[:HARD]"},
		{[]string{"nofile="}, "expected NAME=SOFT[:HARD]"},
		{[]string{"=1"}, "expected NAME=SOFT[:HARD]"},
		{[]string{"files=1"}, `unknown limit "files"`},
		{[]string{"NOFILE=1"}, `unknown limit "NOFILE"`},
		{[]string{"nofile=1", "nofile=2"}, "--ulimit nofile is given twice"},
		{[]string{"nofile=2:1"}, "the soft limit is above the hard limit"},
		{[]string{"nofile=unlimited:1"}, "the soft limit is above the hard limit"},
		{[]string{"nofile=-2"}, "soft limit"},
		{[]string{"nofile=1:x"}, "hard limit"},
		{[]string{"nofile=1.5"}, "soft limit"},
		{[]string{"nofile=1048577"}, "fs.nr_open"},
		{[]string{"nofile=1024:unlimited"}, "fs.nr_open"},
	} {
		_, err := parseUlimits(tc.entries)
		if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("parseUlimits(%q) = %v, want an error with %q", tc.entries, err, tc.wantErr)
		}
	}

	if _, err := parseUlimits([]string{"nofile=1048576"}); err != nil {
		t.Errorf("nofile at fs.nr_open: %v", err)
	}
}

// TestFormatRlimits tests the formatting of OCI resource limits into a string
// suitable for the --ulimit flag.
func TestFormatRlimits(t *testing.T) {
	got := formatRlimits([]specs.POSIXRlimit{
		{Type: "RLIMIT_CORE", Soft: 0, Hard: math.MaxUint64},
		{Type: "RLIMIT_NOFILE", Soft: 65536, Hard: 65536},
	})
	if want := "core=0:unlimited nofile=65536:65536"; got != want {
		t.Errorf("formatRlimits = %q, want %q", got, want)
	}
}

// TestMaxOpenFilesOption tests the parsing and validation of the --max-open-files option.
func TestMaxOpenFilesOption(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		want    uint64
		wantErr string
	}{
		{nil, 0, ""},
		{[]string{"--max-open-files", "65536"}, 65536, ""},
		{[]string{"--max-open-files", "64"}, 64, ""},
		{[]string{"--max-open-files", "63"}, 0, "at least 64"},
		{[]string{"--max-open-files", "0"}, 0, "at least 64"},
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
