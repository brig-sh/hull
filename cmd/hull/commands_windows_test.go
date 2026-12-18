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

//go:build windows

package main

import (
	"bytes"
	"testing"

	"github.com/brig-sh/hull/pkg/store"
)

// Listing takes no store lock, so ps works on Windows before the lock is
// ported, and an empty store lists nothing.
func TestWindowsPsListsAnEmptyStore(t *testing.T) {
	s, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := renderInstances(s, &out); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != "No instances found\n" {
		t.Fatalf("ps on an empty store printed %q", got)
	}
}
