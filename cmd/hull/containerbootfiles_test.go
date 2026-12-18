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

//go:build darwin || windows

package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
)

// cpioEntry is one member of a newc archive.
type cpioEntry struct {
	name, data string
}

// readNewc reads every member of the concatenated newc archives in b, the
// trailers left out. It is the format the kernel unpacks an initrd in.
func readNewc(t *testing.T, b []byte) []cpioEntry {
	t.Helper()
	pad := func(n int) int { return (n + 3) &^ 3 }
	var out []cpioEntry
	for off := 0; off < len(b); {
		if len(b)-off < 110 || string(b[off:off+6]) != "070701" {
			t.Fatalf("no newc header at offset %d", off)
		}
		field := func(i int) int {
			v, err := strconv.ParseUint(string(b[off+6+8*i:off+14+8*i]), 16, 32)
			if err != nil {
				t.Fatalf("header field %d at offset %d: %v", i, off, err)
			}
			return int(v)
		}
		size, nameSize := field(6), field(11)
		nameStart := off + 110
		name := string(b[nameStart : nameStart+nameSize-1])
		dataStart := off + pad(110+nameSize)
		data := string(b[dataStart : dataStart+size])
		off = dataStart + pad(size)
		if name != "TRAILER!!!" {
			out = append(out, cpioEntry{name, data})
		}
	}
	return out
}

// The files and their order are what the published boot initrd's init
// reads. Every field set writes every file, in the order runInstance wrote
// them before addContainerBootFiles existed.
func TestAddContainerBootFilesWritesTheGuestContract(t *testing.T) {
	initrdPath := filepath.Join(t.TempDir(), "container-boot-initrd")
	err := addContainerBootFiles(initrdPath, containerBootFiles{
		cmdLine:     []string{"/bin/sh", "-c", "echo hi"},
		env:         []string{"PATH=/bin", "HOME=/root"},
		mounts:      "share0\t/w\trw\n",
		overlay:     true,
		rootfsLower: "block:disk0:ext4",
		rootfsUpper: "block:disk1",
		resolver:    "10.87.0.1",
		epoch:       "1700000000\n",
		hosts:       "127.0.0.1\tlocalhost\n",
		hostname:    "web",
		rosetta:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(initrdPath)
	if err != nil {
		t.Fatal(err)
	}
	want := []cpioEntry{
		{"/urunc-cmd", "/bin/sh\n-c\necho hi\n"},
		{"/urunc-env", "PATH=/bin\nHOME=/root\n"},
		{"/urunc-mounts", "share0\t/w\trw\n"},
		{"/urunc-overlay", "true\n"},
		{"/urunc-rootfs-lower", "block:disk0:ext4\n"},
		{"/urunc-rootfs-upper", "block:disk1\n"},
		{"/urunc-resolv.conf", "nameserver 10.87.0.1\n"},
		{"/urunc-epoch", "1700000000\n"},
		{"/urunc-hosts", "127.0.0.1\tlocalhost\n"},
		{"/urunc-hostname", "web\n"},
		{"/urunc-rosetta", "true\n"},
	}
	if got := readNewc(t, b); !reflect.DeepEqual(got, want) {
		t.Fatalf("initrd members:\n got %q\nwant %q", got, want)
	}
}

// The command and the environment are always written, an empty one as a
// single newline; everything else is left out when it is empty.
func TestAddContainerBootFilesLeavesOutWhatIsEmpty(t *testing.T) {
	initrdPath := filepath.Join(t.TempDir(), "container-boot-initrd")
	if err := addContainerBootFiles(initrdPath, containerBootFiles{cmdLine: []string{"true"}}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(initrdPath)
	if err != nil {
		t.Fatal(err)
	}
	want := []cpioEntry{{"/urunc-cmd", "true\n"}, {"/urunc-env", "\n"}}
	if got := readNewc(t, b); !reflect.DeepEqual(got, want) {
		t.Fatalf("initrd members:\n got %q\nwant %q", got, want)
	}
}

// A host name that is not one DNS label writes no /urunc-hostname, the same
// check the kernel's ip= gets, so the line and the file never disagree.
func TestAddContainerBootFilesLeavesOutAnInvalidHostname(t *testing.T) {
	initrdPath := filepath.Join(t.TempDir(), "container-boot-initrd")
	err := addContainerBootFiles(initrdPath, containerBootFiles{cmdLine: []string{"true"}, hostname: "a.b"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(initrdPath)
	if err != nil {
		t.Fatal(err)
	}
	want := []cpioEntry{{"/urunc-cmd", "true\n"}, {"/urunc-env", "\n"}}
	if got := readNewc(t, b); !reflect.DeepEqual(got, want) {
		t.Fatalf("initrd members:\n got %q\nwant %q", got, want)
	}
}
