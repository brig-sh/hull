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

package cni

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// childNetns pins a fresh network namespace at a path under a temporary
// directory and returns the path, or skips the test when this process
// cannot make one: it needs root, and a kernel and a sandbox that let it
// unshare a network namespace.
func childNetns(t *testing.T) string {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("creating a network namespace needs root")
	}
	pin := filepath.Join(t.TempDir(), "netns")
	errc := make(chan error, 1)
	back := make(chan error, 1)
	go func() {
		// The thread goes back to the test's namespace before it is
		// unlocked. Left in the new one for the runtime to end, it would
		// hold that namespace for the rest of the run whenever it is the
		// main thread, which Go parks for good rather than end.
		runtime.LockOSThread()
		self, err := os.Open("/proc/thread-self/ns/net")
		if err != nil {
			runtime.UnlockOSThread()
			errc <- err
			back <- nil
			return
		}
		defer func() { _ = self.Close() }()
		err = unix.Unshare(unix.CLONE_NEWNET)
		if err == nil {
			err = PinNetns("/proc/thread-self/ns/net", pin)
		}
		errc <- err
		rerr := unix.Setns(int(self.Fd()), unix.CLONE_NEWNET)
		if rerr == nil {
			runtime.UnlockOSThread()
		}
		back <- rerr
	}()
	err := <-errc
	rerr := <-back
	if err == nil {
		// After TempDir's cleanup is registered, so it runs first.
		t.Cleanup(func() {
			err := UnpinNetns(pin)
			if err != nil {
				t.Error(err)
			}
		})
	}
	if rerr != nil {
		t.Fatalf("return to the test's network namespace: %v", rerr)
	}
	if err != nil {
		t.Skipf("cannot pin a fresh network namespace: %v", err)
	}
	return pin
}

// The tap is created in the pinned namespace, not hull's, with the address,
// the MTU, up, and the default route through the gateway; a frame written to
// it goes; and DeleteLink removes it.
func TestCreateTapInAChildNetns(t *testing.T) {
	pin := childNetns(t)
	addr := netip.MustParsePrefix("10.87.0.10/24")
	gw := netip.MustParseAddr("10.87.0.1")

	tap, err := CreateTap(pin, "eth0", addr, gw)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tap.Close() }()

	err = inNetns(pin, func() error {
		h, err := netlink.NewHandle(unix.NETLINK_ROUTE)
		if err != nil {
			return err
		}
		defer h.Close()
		link, err := h.LinkByName("eth0")
		if err != nil {
			return err
		}
		if link.Type() != "tuntap" {
			t.Errorf("link type = %q, want tuntap", link.Type())
		}
		attrs := link.Attrs()
		if attrs.MTU != 1500 {
			t.Errorf("MTU = %d, want 1500", attrs.MTU)
		}
		if attrs.Flags&net.FlagUp == 0 {
			t.Errorf("flags = %v, want up", attrs.Flags)
		}
		addrs, err := h.AddrList(link, netlink.FAMILY_V4)
		if err != nil {
			return err
		}
		if len(addrs) != 1 || addrs[0].IPNet.String() != "10.87.0.10/24" {
			t.Errorf("addresses = %v, want 10.87.0.10/24", addrs)
		}
		routes, err := h.RouteList(link, netlink.FAMILY_V4)
		if err != nil {
			return err
		}
		found := false
		for _, r := range routes {
			if (r.Dst == nil || r.Dst.String() == "0.0.0.0/0") && r.Gw.Equal(gw.AsSlice()) {
				found = true
			}
		}
		if !found {
			t.Errorf("routes = %+v, want a default route through %s", routes, gw)
		}
		mac, err := TapHardwareAddr(tap)
		if err != nil {
			return err
		}
		if mac.String() != attrs.HardwareAddr.String() {
			t.Errorf("TapHardwareAddr = %s, want the link's %s", mac, attrs.HardwareAddr)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// hull's own namespace has no such tap. A host may have an eth0 of its
	// own, which is not one.
	link, err := netlink.LinkByName("eth0")
	if err == nil && link.Type() == "tuntap" {
		t.Error("the tap is in hull's network namespace")
	}

	// A broadcast ARP request for the gateway.
	frame := make([]byte, 42)
	copy(frame, []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff})
	copy(frame[6:], []byte{0x02, 0, 0, 0, 0, 1})
	frame[12], frame[13] = 0x08, 0x06
	_, err = tap.Write(frame)
	if err != nil {
		t.Errorf("write a frame to the tap: %v", err)
	}

	err = DeleteLink(pin, "eth0")
	if err != nil {
		t.Fatal(err)
	}
	err = inNetns(pin, func() error {
		_, err := netlink.LinkByName("eth0")
		var notFound netlink.LinkNotFoundError
		if !errors.As(err, &notFound) {
			t.Errorf("after DeleteLink: LinkByName = %v, want it gone", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// A link that is gone is not an error.
	err = DeleteLink(pin, "eth0")
	if err != nil {
		t.Errorf("DeleteLink of a missing link: %v", err)
	}
}

// netnsHolders returns the threads of this process that are in the network
// namespace whose inode is ino.
func netnsHolders(t *testing.T, ino uint64) []string {
	t.Helper()
	want := fmt.Sprintf("net:[%d]", ino)
	tasks, err := filepath.Glob("/proc/self/task/*/ns/net")
	if err != nil {
		t.Fatal(err)
	}
	var held []string
	for _, p := range tasks {
		l, err := os.Readlink(p)
		if err == nil && l == want {
			held = append(held, p)
		}
	}
	return held
}

// tapAttached reports whether the tap f is a descriptor of still has its
// device: TUNGETIFF fails with EBADFD once the kernel has detached the
// descriptor, which it does when it unregisters the device.
func tapAttached(t *testing.T, f *os.File) bool {
	t.Helper()
	var ifr [unix.IFNAMSIZ + 24]byte
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), unix.TUNGETIFF, uintptr(unsafe.Pointer(&ifr[0])))
	switch errno {
	case 0:
		return true
	case unix.EBADFD:
		return false
	}
	t.Fatalf("TUNGETIFF: %v", errno)
	return false
}

// The descriptor the gateway holds does not keep the container's namespace:
// once the pin goes, nothing holds the namespace, the kernel destroys it and
// unregisters the tap with it although nobody deleted the link, and the
// descriptor fails, which is when the gateway forgets the member. Each round
// checks first that no thread of the test is in the namespace, so a pass is
// not a namespace the test itself kept.
func TestTapDescriptorDoesNotHoldTheNetns(t *testing.T) {
	for round := range 3 {
		pin := childNetns(t)
		var st unix.Stat_t
		err := unix.Stat(pin, &st)
		if err != nil {
			t.Fatal(err)
		}
		tap, err := CreateTap(pin, "eth0", netip.MustParsePrefix("10.87.0.10/24"), netip.MustParseAddr("10.87.0.1"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tap.Close() })
		if held := netnsHolders(t, st.Ino); len(held) != 0 {
			t.Fatalf("round %d: the test's threads %v are in the namespace, which would keep it", round, held)
		}
		if !tapAttached(t, tap) {
			t.Fatalf("round %d: the tap has no device before its namespace was released", round)
		}
		err = UnpinNetns(pin)
		if err != nil {
			t.Fatal(err)
		}
		fds := []unix.PollFd{{Fd: int32(tap.Fd()), Events: unix.POLLIN}}
		deadline := time.Now().Add(10 * time.Second)
		for fds[0].Revents&(unix.POLLERR|unix.POLLHUP) == 0 {
			if time.Now().After(deadline) {
				t.Fatalf("round %d: the tap's descriptor still polls %#x 10 s after its namespace was released",
					round, fds[0].Revents)
			}
			_, err = unix.Poll(fds, 200)
			if err != nil && !errors.Is(err, unix.EINTR) {
				t.Fatal(err)
			}
		}
		if tapAttached(t, tap) {
			t.Errorf("round %d: the tap still has its device after its namespace went", round)
		}
		// A frame the kernel queued before the tap went may still be read;
		// after that a read fails.
		buf := make([]byte, 2048)
		failed := false
		for range 64 {
			if _, err = tap.Read(buf); err != nil {
				failed = true
				break
			}
		}
		if !failed {
			t.Errorf("round %d: 64 reads on the tap of a released namespace succeeded", round)
		}
	}
}

// A user without CAP_NET_ADMIN is told so, instead of a bare EPERM.
func TestCreateTapRefusesWithoutCapability(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root has CAP_NET_ADMIN")
	}
	_, err := CreateTap("/proc/self/ns/net", "eth0", netip.MustParsePrefix("10.87.0.10/24"),
		netip.MustParseAddr("10.87.0.1"))
	if err == nil || !errors.Is(err, ErrNeedsNetAdmin) ||
		!strings.Contains(err.Error(), "needs CAP_NET_ADMIN there: run the daemon and hull as root") {
		t.Errorf("CreateTap as a user: error = %v, want the CAP_NET_ADMIN sentence", err)
	}
	err = DeleteLink("/proc/self/ns/net", "eth0")
	if err == nil || !errors.Is(err, ErrNeedsNetAdmin) {
		t.Errorf("DeleteLink as a user: error = %v, want the CAP_NET_ADMIN sentence", err)
	}
}
