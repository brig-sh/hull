// Copyright (c) 2023-2026, Nubificus LTD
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

package unikernels

import (
	"errors"
	"testing"
)

func TestFreeBSDCommandString(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		freebsd  *FreeBSD
		expected string
	}{
		{
			name:     "ufs rootfs",
			freebsd:  &FreeBSD{InitPath: "/sbin/init", BlockFsType: freeBSDufs},
			expected: "vfs.root.mountfrom=ufs:/dev/vtbd0 init_path=/sbin/init",
		},
		{
			name:     "9pfs rootfs",
			freebsd:  &FreeBSD{InitPath: "/sbin/init", RootFsType: "9pfs"},
			expected: "vfs.root.mountfrom=p9fs:fs0 init_path=/sbin/init",
		},
		{
			name:     "no init path",
			freebsd:  &FreeBSD{BlockFsType: freeBSDufs},
			expected: "vfs.root.mountfrom=ufs:/dev/vtbd0",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			result, err := tc.freebsd.CommandString()
			if err != nil {
				t.Fatal(err)
			}
			if result != tc.expected {
				t.Errorf("got %q, want %q", result, tc.expected)
			}
		})
	}
}

func TestFreeBSDUsesUrunit(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		cmd  []string
		want bool
	}{
		{[]string{"/urunit", "/bin/sh"}, true},
		{[]string{"urunit"}, true},
		{[]string{"/sbin/init"}, false},
		{nil, false},
	} {
		if got := usesUrunit(tc.cmd); got != tc.want {
			t.Errorf("usesUrunit(%q): got %v, want %v", tc.cmd, got, tc.want)
		}
	}
}

// An image whose own command is the init: Init takes its first token as
// init_path and the line carries no URUNIT_* variables.
func TestFreeBSDPlainInit(t *testing.T) {
	t.Parallel()

	f := newFreeBSD()
	err := f.Init(Params{
		CmdLine:    []string{"/sbin/init"},
		IP:         "172.17.0.2",
		Mask:       "255.255.0.0",
		Gateway:    "172.17.0.1",
		RootfsType: "block",
	})
	if err != nil {
		t.Fatal(err)
	}
	if f.InitPath != "/sbin/init" || f.RootFsType != "block" || f.BlockFsType != freeBSDufs {
		t.Errorf("fields: %+v", f)
	}
	cmd, err := f.CommandString()
	if err != nil {
		t.Fatal(err)
	}
	if want := "vfs.root.mountfrom=ufs:/dev/vtbd0 init_path=/sbin/init"; cmd != want {
		t.Errorf("got %q, want %q", cmd, want)
	}
}

func TestFreeBSDInitRootfsType(t *testing.T) {
	t.Parallel()

	for _, rootfs := range []string{"initrd", "virtiofs", "raw", ""} {
		f := newFreeBSD()
		err := f.Init(Params{CmdLine: []string{"/bin/sh"}, RootfsType: rootfs})
		if err == nil {
			t.Errorf("rootfs type %q was accepted", rootfs)
		}
	}

	for _, rootfs := range []string{"block", "9pfs"} {
		f := newFreeBSD()
		err := f.Init(Params{CmdLine: []string{"/bin/sh"}, RootfsType: rootfs})
		if err != nil {
			t.Errorf("rootfs type %q: %v", rootfs, err)
		}
	}
}

// urunit as init reads its configuration from a block device hull does not
// attach, so Init refuses it whatever the rootfs.
func TestFreeBSDRefusesUrunit(t *testing.T) {
	t.Parallel()

	for _, rootfs := range []string{"block", "9pfs"} {
		f := newFreeBSD()
		err := f.Init(Params{CmdLine: []string{"/urunit", "/bin/sh"}, RootfsType: rootfs})
		if !errors.Is(err, ErrFreeBSDUrunit) {
			t.Errorf("rootfs %q: got %v, want %v", rootfs, err, ErrFreeBSDUrunit)
		}
	}
}
