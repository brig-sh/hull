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

//go:build darwin

package main

// Every process a process instance starts, its run's and each exec's, leads
// a session of its own, and so a process group, which stop walks as well as
// the processes' parents. A process that left the group and lost its parent
// is still found by its sandbox: the instance's profile lets it read a marker
// file in the instance directory, marker-<token>, which every other hull
// profile denies with the store, and the kernel answers for that
// (hostproc.SandboxMark). An exec runs under the same profile with a marker of
// its own added, so the end of the exec finds what it left. Nothing the
// process does to its environment, group or session changes that answer.
// How the streams reach the user's terminal is processterm_darwin.go's.

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"

	"github.com/brig-sh/hull/internal/hostproc"
	"github.com/brig-sh/hull/internal/seatbelt"
	"github.com/brig-sh/hull/pkg/store"
)

// newProcessToken returns a fresh random instance or exec token: 32 hex
// digits.
func newProcessToken() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// validToken reports whether token is one newProcessToken made, and so a safe
// file name.
func validToken(token string) bool {
	b, err := hex.DecodeString(token)
	return err == nil && len(b) == 16
}

// processMarkerPath is the marker file of the instance whose real directory is
// dir and whose token is token.
func processMarkerPath(dir, token string) string {
	return filepath.Join(dir, "marker-"+token)
}

// writeMarker creates the empty marker file path. sandbox_check reports a
// path that does not exist as denied, so the marker identifies nothing until
// it is there. A file already there is an error: the token is new.
func writeMarker(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("writing the sandbox marker: %w", err)
	}
	return f.Close()
}

// processInstanceDirOf is the directory of the instance state describes, or
// "" when it cannot be told without a store: then it is the directory of the
// record's log, when that is named after the instance.
func processInstanceDirOf(s *store.Store, state *store.InstanceState) string {
	if s != nil {
		return s.InstanceDir(state.ID)
	}
	if state.LogFile == "" {
		return ""
	}
	dir := filepath.Dir(state.LogFile)
	if filepath.Base(dir) != state.ID {
		return ""
	}
	return dir
}

// processMark is what tells the processes of the instance state describes
// from every other: its sandbox lets them read the instance's marker and
// denies them its profile.sb. A record with no valid token, or whose directory
// cannot be told, has no mark, and its zero value holds no process.
func processMark(s *store.Store, state *store.InstanceState) hostproc.SandboxMark {
	dir := processInstanceDirOf(s, state)
	if dir == "" || !validToken(state.ProcessToken) {
		return hostproc.SandboxMark{}
	}
	dir = realOr(dir)
	return hostproc.SandboxMark{
		Allowed: processMarkerPath(dir, state.ProcessToken),
		// processProfilePath's file: s may be nil here.
		Control: filepath.Join(dir, "profile.sb"),
	}
}

// execProfile writes what one exec runs under: the instance's profile with an
// allow of a marker of the exec's own (seatbelt.WithMarker), and that marker,
// both named after a fresh exec token. It returns the profile's path, the
// exec's mark, and a function that removes both files. The exec's processes
// hold the instance's mark too, so a stop finds them as it finds the run's.
//
// A record with no valid token has no marker of its own either; the exec then
// runs under the instance's profile, and what it leaves is found only by its
// group.
func execProfile(s *store.Store, state *store.InstanceState) (string, hostproc.SandboxMark, func(), error) {
	profilePath := processProfilePath(s, state.ID)
	inst := processMark(s, state)
	if inst.Allowed == "" {
		return profilePath, hostproc.SandboxMark{}, func() {}, nil
	}
	profile, err := os.ReadFile(profilePath)
	if err != nil {
		return "", hostproc.SandboxMark{}, nil, fmt.Errorf("reading the sandbox profile: %w", err)
	}
	token, err := newProcessToken()
	if err != nil {
		return "", hostproc.SandboxMark{}, nil, err
	}
	dir := filepath.Dir(inst.Allowed)
	mark := hostproc.SandboxMark{Allowed: filepath.Join(dir, "exec-"+token+".marker"), Control: inst.Control}
	text, err := seatbelt.WithMarker(string(profile), mark.Allowed)
	if err != nil {
		return "", hostproc.SandboxMark{}, nil, fmt.Errorf("instance %s: %w", state.ID, err)
	}
	path := filepath.Join(dir, "exec-"+token+".sb")
	remove := func() {
		_ = os.Remove(path)
		_ = os.Remove(mark.Allowed)
	}
	if err := writeMarker(mark.Allowed); err != nil {
		return "", hostproc.SandboxMark{}, nil, err
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		remove()
		return "", hostproc.SandboxMark{}, nil, fmt.Errorf("writing the exec's sandbox profile: %w", err)
	}
	return path, mark, remove, nil
}
