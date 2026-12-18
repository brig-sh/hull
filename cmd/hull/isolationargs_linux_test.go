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
	"context"
	"testing"

	"github.com/urfave/cli/v3"
)

func TestUsernsFlag(t *testing.T) {
	parse := func(args ...string) string {
		t.Helper()
		var got string
		cmd := &cli.Command{
			Name:  "run",
			Flags: []cli.Flag{usernsFlag()},
			Action: func(_ context.Context, cmd *cli.Command) error {
				got = cmd.String("userns")
				return nil
			},
		}
		if err := cmd.Run(context.Background(), append([]string{"run"}, args...)); err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := parse(); got != "auto" {
		t.Errorf("--userns defaults to %q, want auto", got)
	}
	for _, v := range []string{"on", "off", "auto"} {
		if got := parse("--userns", v); got != v {
			t.Errorf("--userns %s parsed as %q", v, got)
		}
	}
}
