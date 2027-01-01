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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/containerd/errdefs"
	"github.com/urfave/cli/v3"

	"github.com/brig-sh/hull/internal/containerd"
	"github.com/brig-sh/hull/pkg/store"
)

// stopInstance ends an instance's task and deletes it, in the words macOS
// uses. The container, its snapshot and its log stay until hull rm.
func stopInstance(ctx context.Context, cmd *cli.Command) error {
	args := cmd.Args()
	if args.Len() == 0 {
		return errors.New("instance ID required")
	}
	instanceID := args.First()
	err := store.ValidateInstanceID(instanceID)
	if err != nil {
		return err
	}

	c, err := connectContainerd(ctx, cmd)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()

	timeout := time.Duration(cmd.Int("timeout")) * time.Second
	// A paused monitor cannot act on SIGTERM, and stop does not continue it:
	// the guest then runs no further instruction. So the wait for a graceful
	// end is skipped, and the SIGKILL that follows ends the monitor as it
	// is. Only a monitor that positively reads as stopped skips the wait.
	// One whose state cannot be read, as for a user /proc hides it from, may
	// be running, and keeps its graceful end.
	inst, err := containerd.LoadInstance(ctx, c, instanceID)
	if err == nil && positivelyPaused(hostVMM, instanceRecord(inst)) {
		timeout = 0
	}
	running, err := containerd.StopInstance(ctx, c, instanceID, timeout, forceKillGrace)
	switch {
	case errdefs.IsNotFound(err):
		return fmt.Errorf("instance not found: %s", instanceID)
	case err != nil:
		return fmt.Errorf("failed to stop instance: %w", err)
	}
	// Whoever deleted the task, its postStop hook may have failed.
	dir, err := instanceNetDir(containerd.ResolveNamespace(cmd.String("namespace")), instanceID)
	if err == nil {
		// Nothing shows the detach still to do until hull rm runs it, so
		// say so here, where the failure is reported. The hook also fails
		// when the detach worked and only the cleanup after it did not, and
		// then it leaves no detachPendingFile and hull rm has nothing to
		// retry.
		next := ""
		_, err = os.Stat(filepath.Join(dir, detachPendingFile))
		if err == nil {
			next = "hull rm tries the detach again"
		}
		warnDetachFailure(cmd.ErrWriter, instanceID, dir, next)
	}
	if !running {
		_, err = fmt.Fprintf(cmd.Writer, "Instance %s is already stopped\n", instanceID)
		return err
	}
	_, err = fmt.Fprintf(cmd.Writer, "Instance %s stopped\n", instanceID)
	return err
}
