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

package hvicmd

import (
	"reflect"
	"strings"
	"testing"
)

func TestArgsFull(t *testing.T) {
	got, err := Boot{
		Path:       `D:\hvi\hvi.exe`,
		Kernel:     `D:\k\bzImage`,
		Initramfs:  `D:\k\initrd`,
		MemMiB:     256,
		CPUs:       2,
		Cmdline:    "panic=-1 console=ttyS0",
		Disks:      []Disk{{Path: `D:\i\rootfs.ext4`, ReadOnly: true}, {Path: `D:\i\upper.ext4`}},
		Shares:     []Share{{Tag: "share0", Path: `D:\ws`, ReadOnly: true}, {Tag: "share1", Path: `D:\w2`, UID: 1000, GID: 100}},
		NetGateway: `D:\g\gw.sock.qemu`,
		NetMAC:     "52:54:00:01:02:03",
		AgentSock:  `D:\i\agent.sock`,
		NoSandbox:  true,
	}.Args()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`D:\hvi\hvi.exe`, "boot",
		"--kernel", `D:\k\bzImage`,
		"--mem-mib", "256",
		"--cpus", "2",
		"--initramfs", `D:\k\initrd`,
		"--cmdline", "panic=-1 console=ttyS0",
		"--disk", `path=D:\i\rootfs.ext4,readonly=on,serial=disk0`,
		"--disk", `path=D:\i\upper.ext4,serial=disk1`,
		"--fs", `tag=share0,path=D:\ws,readonly=on`,
		"--fs", `tag=share1,path=D:\w2,uid=1000,gid=100`,
		"--net-gateway", `D:\g\gw.sock.qemu`,
		"--net-mac", "52:54:00:01:02:03",
		"--agent-sock", `D:\i\agent.sock`,
		"--no-sandbox",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("argv\n got %q\nwant %q", got, want)
	}
}

func TestArgsDefaults(t *testing.T) {
	got, err := Boot{Path: "hvi", Kernel: "k"}.Args()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"hvi", "boot", "--kernel", "k", "--mem-mib", "256", "--cpus", "1"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("argv %q, want %q", got, want)
	}
}

func TestArgsRefusals(t *testing.T) {
	base := Boot{Path: "hvi", Kernel: "k"}
	cases := []struct {
		name string
		mod  func(*Boot)
		want string
	}{
		{"no path", func(b *Boot) { b.Path = "" }, "no hvi binary"},
		{"no kernel", func(b *Boot) { b.Kernel = "" }, "no kernel"},
		{"empty disk", func(b *Boot) { b.Disks = []Disk{{}} }, "has no path"},
		{"duplicate disk", func(b *Boot) { b.Disks = []Disk{{Path: "a"}, {Path: "a"}} }, "duplicate block device"},
		{"comma in disk", func(b *Boot) { b.Disks = []Disk{{Path: "a,b"}} }, "comma"},
		{"comma in share path", func(b *Boot) { b.Shares = []Share{{Tag: "t", Path: "a,b"}} }, "comma"},
		{"comma in tag", func(b *Boot) { b.Shares = []Share{{Tag: "t,x", Path: "a"}} }, "comma"},
		{"duplicate tag", func(b *Boot) { b.Shares = []Share{{Tag: "t", Path: "a"}, {Tag: "t", Path: "b"}} }, "duplicate hvi virtio-fs tag"},
		{"share without tag", func(b *Boot) { b.Shares = []Share{{Path: "a"}} }, "require a path and tag"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := base
			tc.mod(&b)
			_, err := b.Args()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %v, want one containing %q", err, tc.want)
			}
		})
	}
}
