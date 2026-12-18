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

//go:build windows

package main

import (
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// A proxy member does not join a control socket in a directory that is
// not owner-only. A gateway there could belong to another user, who would
// then see every request the instance sends.
func TestWindowsProxyJoinRefusesASocketInAnOpenDirectory(t *testing.T) {
	vn := proxyTestNetwork(t)
	sock := proxyTestControlSocket(t, vn)
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	setDirDACL(t, filepath.Dir(sock),
		"D:PAI(A;OICI;FA;;;WD)(A;OICI;FA;;;"+user.User.Sid.String()+")(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)")

	conn, addr, err := joinGatewayProxy(sock, "proc-open-dir")
	if err == nil || !strings.Contains(err.Error(), "not owner-only") {
		if conn != nil {
			_ = conn.Close()
		}
		t.Fatalf("joinGatewayProxy in a directory open to Everyone = %q, %v; want a refusal", addr, err)
	}
	t.Logf("refusal: %v", err)
	if got := proxyMembersNamed(t, vn, "proc-open-dir"); len(got) != 0 {
		t.Fatalf("a refused join left members %+v", got)
	}
}
