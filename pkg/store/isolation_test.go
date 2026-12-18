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

package store

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"
)

func TestInstanceStateIsolationRoundTrip(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateInstance("web"); err != nil {
		t.Fatal(err)
	}
	want := &InstanceState{
		ID:               "web",
		ImageDigest:      "sha256:abc",
		PID:              4242,
		Status:           "running",
		StartTime:        time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC),
		LogFile:          "/s/instances/web/log",
		CmdLine:          []string{"/usr/bin/sandbox-exec", "-f", "/s/instances/web/profile.sb"},
		Isolation:        "process",
		ProcessStart:     "1765443600.123456",
		ProcessGroup:     4242,
		LoopbackPorts:    []int{8080, 48711},
		Volumes:          []string{"/Users/me/proj", "/Users/me/data:ro"},
		HostBinary:       "/usr/bin/true",
		HostBinaryDigest: "sha256:0123",
	}
	if err := s.SaveInstance(want); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetInstance("web")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("round trip:\n got %+v\nwant %+v", got, want)
	}
}

// A record written before the fields existed has to read back and write out
// exactly as it did: an older hull reading the file back must not see a key
// it never wrote.
func TestInstanceStateOldRecordHasNoNewKeys(t *testing.T) {
	const old = `{"id":"web","imageDigest":"sha256:abc","pid":42,"qmpSocket":"/s/qmp.sock",` +
		`"status":"running","startTime":"2026-12-11T09:00:00Z","logFile":"/s/log",` +
		`"cmdLine":["hvi","--cpus","2"],"bundleDir":"/s/bundle","mac":"52:54:00:00:00:01",` +
		`"ip":"192.168.64.2","exitedAt":"0001-01-01T00:00:00Z","backend":"hvi"}`
	var state InstanceState
	if err := json.Unmarshal([]byte(old), &state); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(&state)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != old {
		t.Fatalf("an old record re-encodes differently:\n got %s\nwant %s", data, old)
	}
}
