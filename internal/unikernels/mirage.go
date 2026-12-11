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

const MirageUnikernel string = "mirage"

type Mirage struct {
	Command string
	Net     MirageNet
}

type MirageNet struct {
	Address string
	Gateway string
}

func (m *Mirage) CommandString() (string, error) {
	return fmt.Sprintf("%s %s %s", m.Net.Address,
		m.Net.Gateway,
		m.Command), nil
}

func (m *Mirage) SupportsBlock() bool {
	return true
}

func (m *Mirage) SupportsFS(_ string) bool {
	return false
}

// Init renders the address for MirageOS's default network device, "service",
// which takes the unprefixed --ipv4 and --ipv4-gateway options.
func (m *Mirage) Init(data Params) error {
	// An empty mask means no network.
	if data.Mask != "" {
		mask, err := subnetMaskToCIDR(data.Mask)
		if err != nil {
			return err
		}
		m.Net.Address = fmt.Sprintf("--ipv4=%s/%d", data.IP, mask)
		m.Net.Gateway = "--ipv4-gateway=" + data.Gateway
	}

	m.Command = strings.Join(data.CmdLine, " ")

	return nil
}

func newMirage() *Mirage {
	return new(Mirage)
}
