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

package bootassets

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// A kernel that something has open, a scanner or a VM that booted from it,
// cannot be replaced until it lets go. The install waits for that instead of
// failing the pull.
func TestWriteFileReplacesAKernelThatIsOpenForAMoment(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bzImage")
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil,
		windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(700 * time.Millisecond)
		_ = windows.CloseHandle(h)
	}()
	start := time.Now()
	var rec File
	if err := writeFile(path, strings.NewReader("new kernel"), 0o644, &rec); err != nil {
		t.Fatalf("writeFile over an open kernel: %v", err)
	}
	t.Logf("install waited %s for the old kernel to be released", time.Since(start))
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "new kernel" {
		t.Fatalf("kernel = %q, %v", got, err)
	}
	if rec.Size != int64(len("new kernel")) || rec.SHA256 == "" {
		t.Fatalf("record = %+v", rec)
	}
}
