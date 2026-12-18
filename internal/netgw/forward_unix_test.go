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

//go:build !windows

package netgw

import (
	"errors"
	"net"
	"strings"
	"testing"
)

// A port something else on the host already holds is refused as published,
// not as the gateway's own failure. The caller acts on the two the same way:
// the address is taken, pick another.
func TestExposeReportsAPortHeldOutsideTheGatewayAsPublished(t *testing.T) {
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("holding a port: %v", err)
	}
	defer func() { _ = held.Close() }()

	n := forwardNetwork(t)
	_, err = n.Expose(Forward{Local: held.Addr().String(), Remote: "10.87.0.2:80"})
	if !errors.Is(err, ErrForwardExists) {
		t.Fatalf("a port held outside the gateway: %v is not ErrForwardExists", err)
	}
}

// A port refused because this gateway holds it on another address says so.
// Attributing the kernel's refusal to an outsider sends the reader looking
// for a process that is not there. UDP is the case that reaches it on both
// hosts: the set's keys differ, so only the bind refuses.
func TestExposeNamesTheForwardHoldingAPortItCannotBind(t *testing.T) {
	n := forwardNetwork(t)
	_, port := exposeFresh(t, n, Forward{Protocol: "udp", Local: "0.0.0.0", Remote: "10.87.0.2:53"})
	_, err := n.Expose(Forward{Protocol: "udp", Local: "127.0.0.1:" + port, Remote: "10.87.0.3:53"})
	if !errors.Is(err, ErrForwardExists) {
		t.Fatalf("udp beside a published wildcard: %v is not ErrForwardExists", err)
	}
	if strings.Contains(err.Error(), "outside this gateway") {
		t.Fatalf("the holder is this gateway, and the message says otherwise: %v", err)
	}
	if !strings.Contains(err.Error(), "0.0.0.0:"+port) {
		t.Fatalf("the message must name the forward holding the port: %v", err)
	}
}
