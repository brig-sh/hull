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
	"fmt"

	"github.com/containerd/containerd/v2/client"
	"github.com/containerd/errdefs"

	"github.com/brig-sh/hull/internal/containerd"
	"github.com/brig-sh/hull/internal/isolation"
)

// recordedIsolationOf reads the isolation inst runs with from the label hull
// run sets. A container with none, a microVM or one hull did not create,
// reads as a microVM; one with a value this hull does not know is an error
// naming the instance, so no command acts on it as something it is not.
func recordedIsolationOf(inst *containerd.Instance) (string, error) {
	iso, err := isolation.OfRecord(inst.Labels[containerd.LabelIsolation])
	if err != nil {
		return "", fmt.Errorf("instance %s: %w", inst.ID, err)
	}
	return iso, nil
}

// loadIsolation reads the isolation of the instance name, for the commands
// that hold only its name. An error that errdefs.IsNotFound accepts means no
// instance has that name.
//
// It reads the container's labels and not its task, unlike
// containerd.LoadInstance: a shim that does not answer must not keep
// hull rm --force or hull stop from an instance whose isolation its labels
// already say.
func loadIsolation(ctx context.Context, c *client.Client, name string) (string, error) {
	ctr, err := containerd.LoadNamed(ctx, c, name)
	if err != nil {
		return "", err
	}
	info, err := ctr.Info(ctx, client.WithoutRefreshedMetadata)
	if err != nil {
		return "", fmt.Errorf("container %s: %w", ctr.ID(), err)
	}
	return recordedIsolationOf(&containerd.Instance{ID: name, Labels: info.Labels})
}

// checkKnownIsolation fails exec, logs, stop and rm on an instance whose
// isolation this hull does not know, before they act on it, and on a name
// no instance has, in the words macOS uses. containerd's exec, stop and
// remove are the same for a microVM and a process instance, so the
// commands need the isolation only to refuse one they do not know.
func checkKnownIsolation(ctx context.Context, c *client.Client, name string) error {
	_, err := loadIsolation(ctx, c, name)
	if errdefs.IsNotFound(err) {
		return fmt.Errorf("instance not found: %s", name)
	}
	return err
}
