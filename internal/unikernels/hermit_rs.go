// Copyright (c) 2023-2026, Nubificus LTD
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package unikernels

import (
	"fmt"
	"strings"
)

const HermitUnikernel string = "hermit"

type Hermit struct {
	Command string
	Net     HermitNet
}

type HermitNet struct {
	Address string
	Mask    int
	Gateway string
}

func (h *Hermit) CommandString() (string, error) {
	var args []string

	// Hermit takes the gateway as part of ip=<ip>/<prefix>:<gateway>.
	if h.Net.Address != "" {
		ip := fmt.Sprintf("%s/%d", h.Net.Address, h.Net.Mask)
		if h.Net.Gateway != "" {
			ip += ":" + h.Net.Gateway
		}
		args = append(args, "ip="+ip)
	}

	// The "--" separator goes in only between network arguments and
	// application arguments.
	appArgs := strings.TrimSpace(h.Command)
	if len(args) > 0 && appArgs != "" {
		args = append(args, "--")
	}

	if appArgs != "" {
		args = append(args, appArgs)
	}

	return strings.Join(args, " "), nil
}

func (h *Hermit) SupportsBlock() bool {
	return false
}

func (h *Hermit) SupportsFS(fsType string) bool {
	return fsType == "initrd"
}

func (h *Hermit) Init(data Params) error {
	// An empty mask means no network.
	if data.Mask != "" {
		mask, err := subnetMaskToCIDR(data.Mask)
		if err != nil {
			return err
		}
		h.Net.Address = data.IP
		h.Net.Gateway = data.Gateway
		h.Net.Mask = mask
	}

	h.Command = strings.Join(data.CmdLine, " ")

	return nil
}

func newHermit() *Hermit {
	return new(Hermit)
}
