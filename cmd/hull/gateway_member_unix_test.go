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
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// A proxy member joins only a control socket the user or root owns, in a
// directory the user or root owns and nobody else may enter: the gateway's
// reply picks the loopback port the instance's sandbox allows.
func TestVerifyControlSocketUnix(t *testing.T) {
	vn := proxyTestNetwork(t)
	sock := proxyTestControlSocket(t, vn)
	if err := verifyControlSocket(sock); err != nil {
		t.Fatalf("the user's own socket in an owner-only directory: %v", err)
	}
	conn, _, err := joinGatewayProxy(sock, "proc-verified")
	if err != nil {
		t.Fatalf("joinGatewayProxy: %v", err)
	}
	_ = conn.Close()

	dir := filepath.Dir(sock)
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := joinGatewayProxy(sock, "proc-open-dir"); err == nil || !strings.Contains(err.Error(), "owner-only") {
		t.Errorf("a socket in a directory others may enter: %v, want a refusal", err)
	}
	if got := proxyMembersNamed(t, vn, "proc-open-dir"); len(got) != 0 {
		t.Errorf("a refused join left members %+v", got)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	plain := filepath.Join(dir, "plain")
	if err := os.WriteFile(plain, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := verifyControlSocket(plain); err == nil || !strings.Contains(err.Error(), "not a socket") {
		t.Errorf("a regular file: %v, want a refusal", err)
	}
	if err := verifyControlSocket(filepath.Join(dir, "missing.sock")); err == nil {
		t.Error("a missing socket passed")
	}
}

// Under root, a socket or a directory of another user is refused even when
// the directory is owner-only.
func TestVerifyControlSocketForeignOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("chown needs root")
	}
	const nobody = 65534
	dir := shortSocketDir(t)
	sock := filepath.Join(dir, "gw.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	if err := os.Lchown(sock, nobody, nobody); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SUDO_UID", "")
	if err := verifyControlSocket(sock); err == nil || !strings.Contains(err.Error(), "uid 65534") {
		t.Errorf("a socket of uid %d: %v, want a refusal", nobody, err)
	}
	// A root hull under sudo joins the socket of the user sudo ran it for,
	// and no other user's.
	t.Setenv("SUDO_UID", strconv.Itoa(nobody))
	if err := verifyControlSocket(sock); err != nil {
		t.Errorf("a socket of the sudo caller, uid %d: %v", nobody, err)
	}
	t.Setenv("SUDO_UID", strconv.Itoa(nobody-1))
	if err := verifyControlSocket(sock); err == nil || !strings.Contains(err.Error(), "uid 65534") {
		t.Errorf("a socket of uid %d under sudo for uid %d: %v, want a refusal", nobody, nobody-1, err)
	}
	t.Setenv("SUDO_UID", "")
	if err := os.Lchown(sock, 0, 0); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(dir, nobody, nobody); err != nil {
		t.Fatal(err)
	}
	if err := verifyControlSocket(sock); err == nil || !strings.Contains(err.Error(), "uid 65534") {
		t.Errorf("a directory of uid %d: %v, want a refusal", nobody, err)
	}
}
