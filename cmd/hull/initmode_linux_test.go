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
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/brig-sh/hull/internal/containerd"
)

func TestResolveLinuxInit(t *testing.T) {
	dynamic := errors.New("hull at /usr/bin/hull is dynamically linked")
	for _, tc := range []struct {
		mode       string
		hasCommand bool
		binErr     error
		want       containerd.InitMode
		notice     string
		err        string
	}{
		{initAuto, true, nil, containerd.InitHull, "", ""},
		{initAuto, false, nil, containerd.InitHull, "", ""},
		{initAuto, true, dynamic, containerd.InitNone, "runs as PID 1, without hull's init: " + dynamic.Error(), ""},
		{initAuto, false, dynamic, "", "", "cannot run: " + dynamic.Error()},
		{initHull, true, nil, containerd.InitHull, "", ""},
		{initHull, false, nil, containerd.InitHull, "", ""},
		{initHull, true, dynamic, "", "", "--init hull: " + dynamic.Error()},
		{initHull, false, dynamic, "", "", "--init hull: " + dynamic.Error()},
		{initURunit, true, nil, containerd.InitURunit, "exit status reads 1", ""},
		{initURunit, true, dynamic, containerd.InitURunit, "exit status reads 1", ""},
		{initURunit, false, nil, "", "", "--init urunit needs a command"},
		{initURunit, false, dynamic, "", "", "--init urunit needs a command"},
		{initNone, true, nil, containerd.InitNone, "", ""},
		{initNone, true, dynamic, containerd.InitNone, "", ""},
		{initNone, false, nil, "", "", "--init none needs a command"},
		{initNone, false, dynamic, "", "", "--init none needs a command"},
		{"tini", true, nil, "", "", `invalid --init "tini"`},
	} {
		name := fmt.Sprintf("%s/command=%v/binErr=%v", tc.mode, tc.hasCommand, tc.binErr != nil)
		t.Run(name, func(t *testing.T) {
			spec, notice, err := resolveLinuxInit(tc.mode, tc.hasCommand, tc.binErr)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("error = %v, want %q", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatalf("error = %v", err)
			}
			if spec.Mode != tc.want || spec.Binary != "" {
				t.Errorf("spec = %+v, want mode %q and no binary", spec, tc.want)
			}
			if tc.notice == "" && notice != "" || !strings.Contains(notice, tc.notice) {
				t.Errorf("notice = %q, want %q", notice, tc.notice)
			}
		})
	}
}
