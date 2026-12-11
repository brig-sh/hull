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

const MewzUnikernel string = "mewz"

type Mewz struct {
	Command string
	Net     MewzNet
}

type MewzNet struct {
	Address string
	Mask    int
	Gateway string
}

// CommandString renders the network configuration only: Mewz takes no
// application arguments on its command line.
func (m *Mewz) CommandString() (string, error) {
	if m.Net.Address != "" {
		return fmt.Sprintf("ip=%s/%d gateway=%s", m.Net.Address, m.Net.Mask, m.Net.Gateway), nil
	}
	return "", nil
}

func (m *Mewz) SupportsBlock() bool {
	return false
}

func (m *Mewz) SupportsFS(_ string) bool {
	return false
}

func (m *Mewz) Init(data Params) error {
	mask := 24
	if data.Mask != "" {
		var err error
		mask, err = subnetMaskToCIDR(data.Mask)
		if err != nil {
			return err
		}
	}
	m.Command = strings.Join(data.CmdLine, " ")
	m.Net.Address = data.IP
	m.Net.Gateway = data.Gateway
	m.Net.Mask = mask

	return nil
}

func newMewz() *Mewz {
	return new(Mewz)
}
