// Copyright (c) 2026, NOFire AI
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"context"
	"strings"
	"testing"

	"github.com/urfave/cli/v3"
)

func TestValidHostname(t *testing.T) {
	for _, tc := range []struct {
		name string
		ok   bool
	}{
		{"claude-tassos-1a2b3c4d", true},
		{"Box1", true},
		{strings.Repeat("h", 63), true},
		{"", false},
		{strings.Repeat("h", 64), false},
		{"-box", false},
		{"box-", false},
		{"a.b", false},
		{"a:b", false},
		{"a b", false},
		{"a_b", false},
	} {
		if got := validHostname(tc.name); got != tc.ok {
			t.Errorf("validHostname(%q) = %v, want %v", tc.name, got, tc.ok)
		}
	}
}

// An unset --hostname passes as "", so a run without it keeps the default;
// a set one must be a valid name, and the error names the flag.
func TestHostnameOption(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		want    string
		wantErr string
	}{
		{nil, "", ""},
		{[]string{"--hostname", "box"}, "box", ""},
		{[]string{"--hostname", "a.b"}, "", `--hostname "a.b": want one DNS label`},
	} {
		var got string
		var err error
		cmd := &cli.Command{
			Name:  "run",
			Flags: []cli.Flag{hostnameFlag()},
			Action: func(_ context.Context, cmd *cli.Command) error {
				got, err = hostnameOption(cmd)
				return nil
			},
		}
		if runErr := cmd.Run(context.Background(), append([]string{"run"}, tc.args...)); runErr != nil {
			t.Fatalf("%v: %v", tc.args, runErr)
		}
		switch {
		case tc.wantErr == "" && err != nil:
			t.Errorf("hostnameOption(%v) = %v, want %q", tc.args, err, tc.want)
		case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
			t.Errorf("hostnameOption(%v) = %q, %v, want an error with %q", tc.args, got, err, tc.wantErr)
		case got != tc.want:
			t.Errorf("hostnameOption(%v) = %q, want %q", tc.args, got, tc.want)
		}
	}
}

// /urunc-hostname gets the check the kernel's ip= gets, so the initrd and the
// line cannot name two different hosts. A local bundle's config.json is the
// one source nothing else checks.
func TestInitrdHostname(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"claude-tassos-1a2b3c4d", "claude-tassos-1a2b3c4d"},
		{"", ""},
		{"foo.bar", ""},
		{"a:b", ""},
		{"-box", ""},
		{strings.Repeat("a", 64), ""},
	} {
		if got := initrdHostname(tc.in); got != tc.want {
			t.Errorf("initrdHostname(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
