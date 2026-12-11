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
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/opencontainers/runtime-spec/specs-go"
	"github.com/urfave/cli/v3"
)

// ulimitNames maps the names --ulimit accepts to the OCI names
// urunit reads (process.rlimits[].type in the runtime spec).
var ulimitNames = map[string]string{
	"as":         "RLIMIT_AS",
	"core":       "RLIMIT_CORE",
	"cpu":        "RLIMIT_CPU",
	"data":       "RLIMIT_DATA",
	"fsize":      "RLIMIT_FSIZE",
	"locks":      "RLIMIT_LOCKS",
	"memlock":    "RLIMIT_MEMLOCK",
	"msgqueue":   "RLIMIT_MSGQUEUE",
	"nice":       "RLIMIT_NICE",
	"nofile":     "RLIMIT_NOFILE",
	"nproc":      "RLIMIT_NPROC",
	"rss":        "RLIMIT_RSS",
	"rtprio":     "RLIMIT_RTPRIO",
	"rttime":     "RLIMIT_RTTIME",
	"sigpending": "RLIMIT_SIGPENDING",
	"stack":      "RLIMIT_STACK",
}

// maxNofile is the guest kernel's fs.nr_open, the highest RLIMIT_NOFILE it
// lets a process have. A higher one would be refused in the guest, where the
// only trace is a line on the console.
const maxNofile = 1 << 20

// minMaxOpenFiles is the least --max-open-files hvi takes.
const minMaxOpenFiles = 64

// rlimInfinity is RLIM_INFINITY, as the OCI runtime spec writes it.
const rlimInfinity = math.MaxUint64

func ulimitFlag() cli.Flag {
	return &cli.StringSliceFlag{
		Name: "ulimit",
		Usage: "set a resource limit in the guest, as docker's --ulimit: NAME=SOFT[:HARD] " +
			"(e.g. nofile=65536). Use -1 or 'unlimited' for no limit; nofile max 1048576 " +
			"(repeatable)",
	}
}

func maxOpenFilesFlag() cli.Flag {
	return &cli.Uint64Flag{
		Name: "max-open-files",
		Usage: "the most open files hvi may hold on the host for this guest (default: hvi's, 16384). " +
			"Includes every file the guest holds open on the host for this guest. hvi only",
	}
}

// parseUlimits parses the --ulimit entries into OCI resource limits,
// validatingthe syntax and ensuring that the limits are within the
// allowed range.
func parseUlimits(entries []string) ([]specs.POSIXRlimit, error) {
	seen := make(map[string]bool, len(entries))
	limits := make([]specs.POSIXRlimit, 0, len(entries))
	for _, entry := range entries {
		name, value, ok := strings.Cut(entry, "=")
		if !ok || name == "" || value == "" {
			return nil, fmt.Errorf("invalid --ulimit %q, expected NAME=SOFT[:HARD]", entry)
		}
		typ, known := ulimitNames[name]
		if !known {
			return nil, fmt.Errorf("invalid --ulimit %q: unknown limit %q, expected one of %s",
				entry, name, strings.Join(ulimitNameList(), ", "))
		}
		if seen[name] {
			return nil, fmt.Errorf("--ulimit %s is given twice", name)
		}
		seen[name] = true

		softStr, hardStr, hasHard := strings.Cut(value, ":")
		soft, err := parseUlimitValue(softStr)
		if err != nil {
			return nil, fmt.Errorf("invalid --ulimit %q: soft limit: %w", entry, err)
		}
		hard := soft
		if hasHard {
			hard, err = parseUlimitValue(hardStr)
			if err != nil {
				return nil, fmt.Errorf("invalid --ulimit %q: hard limit: %w", entry, err)
			}
		}
		if soft > hard {
			return nil, fmt.Errorf("invalid --ulimit %q: the soft limit is above the hard limit", entry)
		}
		if typ == "RLIMIT_NOFILE" && hard > maxNofile {
			return nil, fmt.Errorf("invalid --ulimit %q: the guest kernel allows at most %d open files "+
				"per process (fs.nr_open), and no limit is not an option for nofile", entry, maxNofile)
		}
		limits = append(limits, specs.POSIXRlimit{Type: typ, Soft: soft, Hard: hard})
	}
	sort.Slice(limits, func(i, j int) bool { return limits[i].Type < limits[j].Type })
	return limits, nil
}

// parseUlimitValue parses a single limit value, accepting a non-negative
// integer, or -1 or "unlimited" for no limit.
func parseUlimitValue(s string) (uint64, error) {
	if s == "unlimited" || s == "-1" {
		return rlimInfinity, nil
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%q is not a non-negative integer, -1, or 'unlimited'", s)
	}
	if v == rlimInfinity {
		return rlimInfinity, nil
	}
	return v, nil
}

func ulimitNameList() []string {
	names := make([]string, 0, len(ulimitNames))
	for n := range ulimitNames {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// maxOpenFilesOption returns --max-open-files, 0 when it is not set.
func maxOpenFilesOption(cmd *cli.Command) (uint64, error) {
	if !cmd.IsSet("max-open-files") {
		return 0, nil
	}
	n := cmd.Uint64("max-open-files")
	if n < minMaxOpenFiles {
		return 0, fmt.Errorf("--max-open-files %d: hvi needs at least %d", n, minMaxOpenFiles)
	}
	return n, nil
}

// formatRlimits renders OCI resource limits as a string suitable for the
// --ulimit flag.
func formatRlimits(limits []specs.POSIXRlimit) string {
	parts := make([]string, 0, len(limits))
	for _, l := range limits {
		name := strings.ToLower(strings.TrimPrefix(l.Type, "RLIMIT_"))
		parts = append(parts, fmt.Sprintf("%s=%s:%s", name, formatRlim(l.Soft), formatRlim(l.Hard)))
	}
	return strings.Join(parts, " ")
}

func formatRlim(v uint64) string {
	if v == rlimInfinity {
		return "unlimited"
	}
	return strconv.FormatUint(v, 10)
}
