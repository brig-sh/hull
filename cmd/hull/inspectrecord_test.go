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

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"runtime"
	"strings"
	"testing"

	"github.com/brig-sh/hull/internal/isolation"
	"github.com/brig-sh/hull/pkg/store"
)

// inspectJSON prints state the way inspect does and decodes it back.
func inspectJSON(t *testing.T, state *store.InstanceState) (string, map[string]any) {
	t.Helper()
	rec, err := newInspectRecord(state)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := printJSON(&out, rec); err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(out.Bytes(), &m); err != nil {
		t.Fatalf("inspect output is not JSON: %v\n%s", err, out.String())
	}
	return out.String(), m
}

func TestInspectRecordDefaultsToMicroVM(t *testing.T) {
	text, m := inspectJSON(t, &store.InstanceState{ID: "old", ImageDigest: "sha256:abc", Status: "running"})
	if m["isolation"] != "microvm" {
		t.Fatalf("isolation %v, want microvm", m["isolation"])
	}
	if strings.Count(text, `"isolation"`) != 1 {
		t.Fatalf("isolation printed more than once:\n%s", text)
	}
	b, _ := m["boundary"].(map[string]any)
	if b["type"] != "microVM" || b["sharedKernel"] != false {
		t.Fatalf("boundary %v", b)
	}
	src, _ := m["source"].(map[string]any)
	if src["type"] != "image" || src["digest"] != "sha256:abc" {
		t.Fatalf("source %v", src)
	}
	// The record's own keys are still there.
	if m["id"] != "old" || m["imageDigest"] != "sha256:abc" {
		t.Fatalf("record keys missing: %v", m)
	}
}

func TestInspectRecordProcessBoundary(t *testing.T) {
	_, m := inspectJSON(t, &store.InstanceState{ID: "p", Isolation: isolation.Process})
	if m["isolation"] != "process" {
		t.Fatalf("isolation %v", m["isolation"])
	}
	b, _ := m["boundary"].(map[string]any)
	want := isolation.BoundaryOf(isolation.Process, runtime.GOOS)
	if b["type"] != "process" || b["sharedKernel"] != true || b["mechanism"] != want.Mechanism || b["note"] != want.Note {
		t.Fatalf("boundary %v, want %+v", b, want)
	}
}

func TestInspectRecordHostSource(t *testing.T) {
	_, m := inspectJSON(t, &store.InstanceState{
		ID: "h", Isolation: isolation.Process,
		HostBinary: "/usr/bin/true", HostBinaryDigest: "sha256:0123abcd",
	})
	src, _ := m["source"].(map[string]any)
	if src["type"] != "host" || src["path"] != "/usr/bin/true" || src["sha256"] != "0123abcd" {
		t.Fatalf("source %v", src)
	}
	if _, ok := src["digest"]; ok {
		t.Fatalf("a host source carries an image digest: %v", src)
	}
}

func TestInspectRecordRefusesUnknownIsolation(t *testing.T) {
	_, err := newInspectRecord(&store.InstanceState{ID: "future", Isolation: "appcontainer"})
	if !errors.Is(err, isolation.ErrUnknown) || !strings.Contains(err.Error(), "instance future") {
		t.Fatalf("unknown isolation: %v", err)
	}
}

func TestInspectRecordKeepsC1Escaping(t *testing.T) {
	text, _ := inspectJSON(t, &store.InstanceState{ID: "x", ImageDigest: "sha256:\u009b31m"})
	if strings.ContainsRune(text, '\u009b') || !strings.Contains(text, `\u009b`) {
		t.Fatalf("C1 control reached the output raw:\n%q", text)
	}
}
