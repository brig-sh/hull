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
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// The stamp round-trips, including the trailing newline it is written with.
func TestUnpackSchemaRoundTrip(t *testing.T) {
	dir := t.TempDir()
	if err := WriteUnpackSchema(dir); err != nil {
		t.Fatalf("WriteUnpackSchema: %v", err)
	}
	if got := ReadUnpackSchema(dir); got != UnpackSchema {
		t.Errorf("ReadUnpackSchema = %d, want %d", got, UnpackSchema)
	}
	fi, err := os.Stat(filepath.Join(dir, unpackSchemaFile))
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if perm := fi.Mode().Perm(); runtime.GOOS != "windows" && perm != 0600 {
		t.Errorf("stamp mode = %04o, want 0600", perm)
	}
}
