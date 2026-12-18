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

//go:build darwin || linux

package main

import (
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// resolveEnvFds reads from a real descriptor the caller holds open. A temp
// file standing in for brig's pipe keeps the test free of a live hull.
func TestResolveEnvFdsReadsFromADescriptor(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "envfd")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.WriteString("FOO=bar\x00SECRET=multi\nline\x00"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	got, err := resolveEnvFds([]string{strconv.Itoa(int(f.Fd()))})
	if err != nil {
		t.Fatalf("resolveEnvFds: %v", err)
	}
	want := []string{"FOO=bar", "SECRET=multi\nline"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestResolveEnvFdsRejectsAStandardStream(t *testing.T) {
	for _, fd := range []string{"0", "1", "2", "notanumber"} {
		if _, err := resolveEnvFds([]string{fd}); err == nil {
			t.Errorf("resolveEnvFds(%q): want an error", fd)
		}
	}
}

func TestResolveEnvFdsRejectsADescriptorNotHeld(t *testing.T) {
	// A high number the process does not hold: dup fails with EBADF here
	// rather than surfacing as an unreadable file later.
	if _, err := resolveEnvFds([]string{"2047"}); err == nil {
		t.Error("want an error for a descriptor the process does not hold")
	}
}

func TestResolveEnvFdsEmptyWhenNoneGiven(t *testing.T) {
	got, err := resolveEnvFds(nil)
	if err != nil {
		t.Fatalf("resolveEnvFds: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("got %q, want empty", got)
	}
}

// The caller cleared FD_CLOEXEC so hull could inherit the descriptor. Once
// read, it must not leak on into the VMM, tar or cp that hull starts later.
func TestResolveEnvFdsRestoresCloseOnExecOnTheCallersDescriptor(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "envfd")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.WriteString("FOO=bar\x00"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	fd := int(f.Fd())
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_SETFD, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveEnvFds([]string{strconv.Itoa(fd)}); err != nil {
		t.Fatalf("resolveEnvFds: %v", err)
	}
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
	if err != nil {
		t.Fatal(err)
	}
	if flags&unix.FD_CLOEXEC == 0 {
		t.Error("the caller's descriptor is still inherited across exec")
	}
}

func TestResolveEnvFdsRefusesMoreThanTheCap(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "envfd")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.WriteString("BIG=" + strings.Repeat("x", maxEnvFdBytes)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	_, err = resolveEnvFds([]string{strconv.Itoa(int(f.Fd()))})
	if err == nil || !strings.Contains(err.Error(), "more than") {
		t.Fatalf("resolveEnvFds over the cap: error = %v, want it refused", err)
	}
}
