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
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"runtime"
	"unsafe"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// A process instance joins the user-mode network gateway through a tap in
// its network namespace: the container's processes see an ordinary
// interface, and the gateway reads and writes the Ethernet frames on the
// other side of it through the tap's descriptor, which the hook hands it.

// ErrNeedsNetAdmin is the error CreateTap and DeleteLink wrap when the
// kernel refuses them for want of CAP_NET_ADMIN in the namespace, or of
// the right to enter it.
var ErrNeedsNetAdmin = errors.New("creating a tap in the container's network namespace needs CAP_NET_ADMIN " +
	"there: run the daemon and hull as root to join a process instance to the gateway")

// tapMTU is the MTU the tap gets, the gateway's.
const tapMTU = 1500

// CreateTap creates the tap name in the network namespace pinned at
// netnsPath, gives it addr, an MTU of 1500 and a default route through gw,
// brings it up, and returns its descriptor. The tap is not persistent: it
// lasts while a descriptor to it is open, or until it is deleted, or until
// its namespace goes. It is opened with IFF_NO_PI, so a read returns one
// whole Ethernet frame and a write takes one.
//
// The descriptor is opened in the caller's namespace, and the tap is made
// there under a name of its own, then moved into netnsPath and renamed. A
// tap's descriptor holds the namespace it was opened in, so one opened in
// the container's would keep that namespace, and the tap, alive for as long
// as the gateway holds it: the namespace would outlive the instance. Opened
// here, it holds hull's, and when the container's namespace goes the kernel
// deletes the tap, the gateway's read on it fails, and the gateway forgets
// the member.
func CreateTap(netnsPath, name string, addr netip.Prefix, gw netip.Addr) (*os.File, error) {
	if !addr.Addr().Is4() || !gw.Is4() {
		return nil, fmt.Errorf("tap %s: want IPv4 addresses, got %s via %s", name, addr, gw)
	}
	target, err := os.Open(netnsPath)
	if err != nil {
		return nil, tapError("open the network namespace "+netnsPath, err)
	}
	defer func() { _ = target.Close() }()
	fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, tapError("open /dev/net/tun", err)
	}
	tap := os.NewFile(uintptr(fd), "tap "+name)
	temp, err := tempTapName()
	if err != nil {
		_ = tap.Close()
		return nil, err
	}
	err = moveTap(fd, temp, int(target.Fd()))
	if err == nil {
		err = inNetns(netnsPath, func() error { return setupTap(temp, name, addr, gw) })
	}
	if err != nil {
		// Closing the only descriptor of a tap that is not persistent
		// deletes it, wherever it is by then.
		_ = tap.Close()
		return nil, err
	}
	return tap, nil
}

// tempTapName is a name for a tap in hull's namespace for the moment
// between its creation and its move: "hulltap" and 8 random hex digits,
// which fits IFNAMSIZ and names no interface of the host's.
func tempTapName() (string, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("hulltap%x", b), nil
}

// moveTap makes fd, an open /dev/net/tun, the tap temp in the calling
// thread's namespace, then moves it to the namespace nsFd.
func moveTap(fd int, temp string, nsFd int) error {
	ifr, err := unix.NewIfreq(temp)
	if err != nil {
		return fmt.Errorf("tap %s: %w", temp, err)
	}
	ifr.SetUint16(unix.IFF_TAP | unix.IFF_NO_PI)
	err = unix.IoctlIfreq(fd, unix.TUNSETIFF, ifr)
	if err != nil {
		return tapError("create the tap "+temp, err)
	}
	h, err := netlink.NewHandle(unix.NETLINK_ROUTE)
	if err != nil {
		return tapError("open a netlink socket", err)
	}
	defer h.Close()
	link, err := h.LinkByName(temp)
	if err != nil {
		return tapError("find the tap "+temp, err)
	}
	err = h.LinkSetNsFd(link, nsFd)
	if err != nil {
		return tapError("move the tap into the container's network namespace", err)
	}
	return nil
}

// setupTap renames the tap temp to name and configures it, in the calling
// thread's network namespace.
func setupTap(temp, name string, addr netip.Prefix, gw netip.Addr) error {
	h, err := netlink.NewHandle(unix.NETLINK_ROUTE)
	if err != nil {
		return tapError("open a netlink socket", err)
	}
	defer h.Close()
	link, err := h.LinkByName(temp)
	if err != nil {
		return tapError("find the tap "+temp, err)
	}
	err = h.LinkSetName(link, name)
	if err != nil {
		return tapError(fmt.Sprintf("rename the tap %s to %s", temp, name), err)
	}
	link, err = h.LinkByName(name)
	if err != nil {
		return tapError("find the tap "+name, err)
	}
	ipnet := &net.IPNet{IP: addr.Addr().AsSlice(), Mask: net.CIDRMask(addr.Bits(), 32)}
	err = h.AddrAdd(link, &netlink.Addr{IPNet: ipnet})
	if err != nil {
		return tapError(fmt.Sprintf("give the tap %s the address %s", name, addr), err)
	}
	err = h.LinkSetMTU(link, tapMTU)
	if err != nil {
		return tapError("set the tap's MTU", err)
	}
	err = h.LinkSetUp(link)
	if err != nil {
		return tapError("bring the tap up", err)
	}
	err = h.RouteAdd(&netlink.Route{LinkIndex: link.Attrs().Index, Gw: gw.AsSlice()})
	if err != nil {
		return tapError("add the default route through "+gw.String(), err)
	}
	return nil
}

// DeleteLink deletes the link name in the network namespace pinned at
// netnsPath. A link that is not there is not an error: the kernel removes a
// tap when its namespace goes, which nothing CreateTap made holds alive.
func DeleteLink(netnsPath, name string) error {
	return inNetns(netnsPath, func() error {
		h, err := netlink.NewHandle(unix.NETLINK_ROUTE)
		if err != nil {
			return tapError("open a netlink socket", err)
		}
		defer h.Close()
		link, err := h.LinkByName(name)
		var notFound netlink.LinkNotFoundError
		if errors.As(err, &notFound) {
			return nil
		}
		if err != nil {
			return tapError("find the link "+name, err)
		}
		err = h.LinkDel(link)
		if err != nil {
			return tapError("delete the link "+name, err)
		}
		return nil
	})
}

// TapHardwareAddr returns the hardware address of the tap f is a
// descriptor of, which the tap driver answers on the descriptor itself, in
// whichever namespace the tap is.
func TapHardwareAddr(f *os.File) (net.HardwareAddr, error) {
	// struct ifreq: the name, then struct sockaddr ifr_hwaddr, whose
	// sa_data starts with the address.
	var ifr [unix.IFNAMSIZ + 24]byte
	conn, err := f.SyscallConn()
	if err != nil {
		return nil, err
	}
	var errno unix.Errno
	err = conn.Control(func(fd uintptr) {
		_, _, errno = unix.Syscall(unix.SYS_IOCTL, fd, unix.SIOCGIFHWADDR, uintptr(unsafe.Pointer(&ifr[0])))
	})
	if err != nil {
		return nil, err
	}
	if errno != 0 {
		return nil, fmt.Errorf("read the tap's hardware address: %w", errno)
	}
	const data = unix.IFNAMSIZ + 2
	return net.HardwareAddr(append([]byte(nil), ifr[data:data+6]...)), nil
}

// inNetns runs fn on a thread in the network namespace at path, and
// returns the thread to its own namespace after. A thread that cannot
// return stays locked, so the runtime ends it with the goroutine rather
// than hand it to other code.
func inNetns(path string, fn func() error) error {
	target, err := os.Open(path)
	if err != nil {
		return tapError("open the network namespace "+path, err)
	}
	defer func() { _ = target.Close() }()
	runtime.LockOSThread()
	self, err := os.Open("/proc/thread-self/ns/net")
	if err != nil {
		runtime.UnlockOSThread()
		return fmt.Errorf("open hull's network namespace: %w", err)
	}
	defer func() { _ = self.Close() }()
	err = unix.Setns(int(target.Fd()), unix.CLONE_NEWNET)
	if err != nil {
		runtime.UnlockOSThread()
		return tapError("enter the network namespace "+path, err)
	}
	ferr := fn()
	err = unix.Setns(int(self.Fd()), unix.CLONE_NEWNET)
	if err != nil {
		return errors.Join(ferr, fmt.Errorf("return to hull's network namespace: %w", err))
	}
	runtime.UnlockOSThread()
	return ferr
}

// tapError wraps err, what the kernel said to step, in ErrNeedsNetAdmin
// when it is a refusal for want of privilege.
func tapError(step string, err error) error {
	if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES) {
		return fmt.Errorf("%w (%s: %w)", ErrNeedsNetAdmin, step, err)
	}
	return fmt.Errorf("%s: %w", step, err)
}
