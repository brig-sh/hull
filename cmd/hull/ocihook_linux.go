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

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"

	specs "github.com/opencontainers/runtime-spec/specs-go"
	"github.com/urfave/cli/v3"
	"golang.org/x/sys/unix"

	"github.com/brig-sh/hull/internal/cni"
	"github.com/brig-sh/hull/internal/containerd"
)

// pinNetns pins a network namespace for the detach, and netnsPinned
// reports whether one is pinned. Variables, so tests run by a user who
// cannot mount can stand in for them.
var (
	pinNetns    = cni.PinNetns
	netnsPinned = cni.Pinned
)

// tapName is the interface a process instance on the gateway gets in its
// network namespace.
const tapName = "eth0"

// createTap, deleteLink and gatewayJoin are what the hook does to join a
// process instance to the gateway and to leave it. Variables, so tests run
// by a user without CAP_NET_ADMIN, and with no gateway, can stand in for
// them.
var (
	createTap   = createTapWithMAC
	deleteLink  = cni.DeleteLink
	gatewayJoin = joinGatewayTap
)

// createTapWithMAC creates the tap as cni.CreateTap does and returns its
// descriptor with its hardware address.
func createTapWithMAC(netns, name string, addr netip.Prefix, gw netip.Addr) (*os.File, string, error) {
	tap, err := cni.CreateTap(netns, name, addr, gw)
	if err != nil {
		return nil, "", err
	}
	mac, err := cni.TapHardwareAddr(tap)
	if err != nil {
		_ = tap.Close()
		return nil, "", errors.Join(err, cni.DeleteLink(netns, name))
	}
	return tap, mac.String(), nil
}

// joinGatewayTap hands tap's descriptor to the gateway whose control socket
// is control, as vz-runner hands it a datagram socket: one byte, with the
// descriptor in SCM_RIGHTS. The gateway serves the tap until a read on it
// fails, so the connection closes as soon as the descriptor is sent, and
// the caller closes its own copy: the one in flight is the gateway's.
func joinGatewayTap(control string, tap *os.File) error {
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: control, Net: "unix"})
	if err != nil {
		return fmt.Errorf("reach the network gateway at %s: %w", control, err)
	}
	defer func() { _ = conn.Close() }()
	_, _, err = conn.WriteMsgUnix([]byte{0}, unix.UnixRights(int(tap.Fd())), nil)
	if err != nil {
		return fmt.Errorf("hand the tap to the network gateway at %s: %w", control, err)
	}
	return nil
}

// hookCacheDir is where the hook has libcni keep its results: "" for
// libcni's own. A variable, so tests run by a user who cannot write
// /var/lib/cni can point it elsewhere.
var hookCacheDir = ""

// internalCommand holds the commands hull runs itself, and no user should.
func internalCommand() *cli.Command {
	return &cli.Command{
		Name:     "internal",
		Usage:    "commands hull runs itself",
		Hidden:   true,
		Commands: []*cli.Command{ociHookCommand()},
	}
}

// ociHookCommand is the OCI hook runNetwork puts in an attached instance's
// spec, and processGatewayNetwork in a process instance's on the gateway,
// with --gateway-sock. The runtime runs it with the container's state on stdin: at
// createRuntime, to attach the instance's network namespace to the
// network, and at postStop, to detach it. hull rm runs it as detach, for a
// postStop the runtime never ran or one whose detach failed; see
// detachLeft.
func ociHookCommand() *cli.Command {
	return &cli.Command{
		Name:      "oci-hook",
		Usage:     "attach an instance to its network (createRuntime) or detach it (postStop)",
		ArgsUsage: "createRuntime|postStop|detach",
		// A path may hold a comma.
		DisableSliceFlagSeparator: true,
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "namespace", Usage: "containerd namespace of the instance"},
			&cli.StringFlag{Name: "network", Usage: "CNI network name"},
			&cli.StringSliceFlag{Name: "cni-path", Usage: "CNI plugin directory (repeatable)"},
			&cli.StringFlag{Name: "cni-netconfpath", Usage: "CNI network configuration directory"},
			&cli.StringFlag{Name: "dir", Usage: "the instance's network directory"},
			&cli.StringFlag{Name: "rootlesskit-state-dir", Usage: "state directory of a rootless daemon's rootlesskit"},
			&cli.StringFlag{Name: "gateway-sock", Usage: "join the network gateway at this control socket through a tap, in place of CNI"},
			&cli.StringFlag{Name: "gateway-cidr", Usage: "with --gateway-sock: the tap's address and prefix"},
			&cli.StringFlag{Name: "gateway-ip", Usage: "with --gateway-sock: the gateway's address, the tap's default route"},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			err := runOCIHook(ctx, cmd)
			if err == nil || cmd.Args().First() == "detach" {
				// hull rm, which runs detach, reads the error from the
				// hook's own output and exit status.
				return err
			}
			// For hull run, stop and rm to report: the runtime's own error
			// does not carry a createRuntime hook's to hull run, and urunc
			// drops the output of a hook that succeeds.
			_ = os.WriteFile(filepath.Join(cmd.String("dir"), containerd.HookErrorFile), []byte(err.Error()+"\n"), 0o644)
			if cmd.Args().First() == "postStop" {
				// The OCI runtime spec has a runtime only warn about a
				// failed postStop hook. urunc 0b1ef07 fails its delete
				// instead, after removing its state, so every later delete
				// fails too and the instance can never be removed. So a
				// failed detach succeeds, and is left for hull to report
				// and for hull rm to retry.
				return nil
			}
			return err
		},
	}
}

func runOCIHook(ctx context.Context, cmd *cli.Command) error {
	// Before stdin is read: the process run again in the namespace reads
	// the state from it.
	err := cni.EnterDetachedNetns(cmd.String("rootlesskit-state-dir"))
	if err != nil {
		return err
	}
	var state specs.State
	err = json.NewDecoder(cmd.Root().Reader).Decode(&state)
	if err != nil {
		return fmt.Errorf("read the container state: %w", err)
	}
	if cmd.String("gateway-sock") != "" {
		return runTapHook(cmd, state)
	}
	cfg := cni.Config{
		PluginDirs: cmd.StringSlice("cni-path"),
		ConfDir:    cmd.String("cni-netconfpath"),
		Network:    cmd.String("network"),
		CacheDir:   hookCacheDir,
	}
	id := cniID(cmd.String("namespace"), state.ID)
	result := filepath.Join(cmd.String("dir"), networkResultFile)
	pin := filepath.Join(cmd.String("dir"), containerd.NetnsPinFile)

	event := cmd.Args().First()
	switch event {
	case "createRuntime":
		if state.Pid <= 0 {
			return errors.New("the container state names no process, so no network namespace to attach")
		}
		err := pinNetns(fmt.Sprintf("/proc/%d/ns/net", state.Pid), pin)
		if err == nil {
			var res cni.Result
			res, err = cfg.Attach(ctx, id, pin)
			if err == nil {
				err = writeResult(result, res)
				if err != nil {
					// Detach while the namespace is pinned: the pin goes
					// below, and a postStop without it leaves the bridge
					// plugin's masquerade rule behind.
					err = errors.Join(err, cfg.Detach(ctx, id, pin))
				}
			}
			if err != nil {
				err = errors.Join(err, cni.UnpinNetns(pin))
			}
		}
		return err
	case "postStop", "detach":
		netns := ""
		if netnsPinned(pin) {
			netns = pin
		}
		pending := filepath.Join(cmd.String("dir"), detachPendingFile)
		err := cfg.Detach(ctx, id, netns)
		if err != nil {
			// The pin stays, so the next try detaches from the namespace,
			// and hull rm runs it before it removes the instance: it fails
			// and keeps the instance, unless forced, until a detach works.
			// Without that, a failed detach would leak the address and the
			// plugins' firewall rules for good.
			if event == "postStop" {
				err = errors.Join(err, markDetachPending(pending, result))
			}
			return err
		}
		err = cni.UnpinNetns(pin)
		for _, path := range []string{result, pending} {
			rerr := os.Remove(path)
			if rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				err = errors.Join(err, rerr)
			}
		}
		return err
	default:
		return fmt.Errorf("unknown hook %q, expected createRuntime, postStop or detach", event)
	}
}

// runTapHook is the hook of a process instance on the gateway, whose
// network is a tap in its namespace that the gateway holds the other end
// of. At createRuntime it pins the namespace, creates the tap there with
// the static address and the gateway as its default route, and hands the
// tap to the gateway. At postStop and detach it deletes the tap, which fails
// the gateway's reads on it, so the gateway forgets the member, and releases
// the pin. No CNI network takes part, and nothing is left running: the
// gateway holds the tap's only descriptor, and that descriptor does not hold
// the namespace, so a delete that fails still ends with the tap gone.
func runTapHook(cmd *cli.Command, state specs.State) error {
	dir := cmd.String("dir")
	result := filepath.Join(dir, networkResultFile)
	pin := filepath.Join(dir, containerd.NetnsPinFile)
	pending := filepath.Join(dir, detachPendingFile)

	event := cmd.Args().First()
	switch event {
	case "createRuntime":
		if state.Pid <= 0 {
			return errors.New("the container state names no process, so no network namespace to attach")
		}
		addr, err := netip.ParsePrefix(cmd.String("gateway-cidr"))
		if err != nil {
			return fmt.Errorf("--gateway-cidr: %w", err)
		}
		gw, err := netip.ParseAddr(cmd.String("gateway-ip"))
		if err != nil {
			return fmt.Errorf("--gateway-ip: %w", err)
		}
		err = pinNetns(fmt.Sprintf("/proc/%d/ns/net", state.Pid), pin)
		if err != nil {
			return err
		}
		err = joinTap(cmd.String("gateway-sock"), pin, result, addr, gw)
		if err != nil {
			return errors.Join(err, cni.UnpinNetns(pin))
		}
		return nil
	case "postStop", "detach":
		var err error
		if netnsPinned(pin) {
			err = deleteLink(pin, tapName)
		}
		// The pin goes whatever the delete did. The tap's descriptor, which
		// the gateway holds, was opened in hull's namespace, not this one
		// (see cni.CreateTap), so once the container's processes and the
		// pin are gone nothing holds the namespace: the kernel deletes the
		// tap with it, and the gateway's read on the tap fails.
		uerr := cni.UnpinNetns(pin)
		if uerr != nil {
			// The pin stays for hull rm, which reads detachPendingFile as
			// a detach still to run.
			if event == "postStop" {
				uerr = errors.Join(uerr, markDetachPending(pending, result))
			}
			return errors.Join(err, uerr)
		}
		for _, path := range []string{result, pending} {
			rerr := os.Remove(path)
			if rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				err = errors.Join(err, rerr)
			}
		}
		return err
	default:
		return fmt.Errorf("unknown hook %q, expected createRuntime, postStop or detach", event)
	}
}

// joinTap creates the tap in the namespace pinned at pin, hands it to the
// gateway at control and records the address at result. When any of it
// fails, the tap is deleted, and the gateway forgets it if it had it.
func joinTap(control, pin, result string, addr netip.Prefix, gw netip.Addr) error {
	tap, mac, err := createTap(pin, tapName, addr, gw)
	if err != nil {
		return err
	}
	err = gatewayJoin(control, tap)
	_ = tap.Close()
	if err == nil {
		err = writeResult(result, cni.Result{IP: addr.Addr().String(), MAC: mac, Gateway: gw.String()})
	}
	if err != nil {
		return errors.Join(err, deleteLink(pin, tapName))
	}
	return nil
}

// markDetachPending leaves pending for hull rm, after a failed detach at
// postStop, in place of the address record result. hull rm reads either one
// as a detach still to run. The record goes, since hull ps would show the
// address on an instance that no longer runs, and may not even hold it any
// more. pending is written first, so the instance never has neither.
func markDetachPending(pending, result string) error {
	err := os.WriteFile(pending, nil, 0o644)
	if err != nil {
		return fmt.Errorf("record the detach for hull rm to retry: %w", err)
	}
	err = os.Remove(result)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// cniID returns the container ID the hook attaches the container id of the
// containerd namespace namespace under. A containerd identifier starts and
// ends with a letter or digit and never holds two of '.', '_' and '-' in a
// row, so the "--" between the two can be nowhere else: no two containers
// share an ID, as namespace a-b's container c and namespace a's container
// b-c would with one '-'. nerdctl's IDs, <namespace>-<64 hex digits>, never
// hold "--", so none of them is a hull instance's either.
func cniID(namespace, id string) string {
	return namespace + "--" + id
}

// writeResult writes res to path whole, so a hull ps that reads it while
// the hook writes finds the old file or the new one, never part of one.
func writeResult(path string, res cni.Result) error {
	data, err := json.Marshal(res)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	err = os.WriteFile(tmp, data, 0o644)
	if err != nil {
		return fmt.Errorf("record the instance's address: %w", err)
	}
	err = os.Rename(tmp, path)
	if err != nil {
		return fmt.Errorf("record the instance's address: %w", err)
	}
	return nil
}
