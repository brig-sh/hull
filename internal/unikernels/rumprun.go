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
	"encoding/json"
	"fmt"
	"strings"
)

const RumprunUnikernel string = "rumprun"
const SubnetMask125 = "128.0.0.0"

type Rumprun struct {
	Command string
	Envs    []string
	Net     RumprunNet
}

type RumprunCmd struct {
	CmdLine string `json:"cmdline"`
}

type RumprunEnv struct {
	Env string `json:"env"`
}

type RumprunNet struct {
	Interface string `json:"if"`
	Cloner    string `json:"cloner"`
	Type      string `json:"type"`
	Method    string `json:"method"`
	Address   string `json:"addr"`
	Mask      string `json:"mask"`
	Gateway   string `json:"gw"`
}

// CommandString renders Rumprun's JSON configuration. Rumprun repeats the
// "env" key once per variable, which is not valid JSON, so the object is
// assembled by hand from marshaled pieces rather than marshaled whole.
// See https://github.com/rumpkernel/rumprun/blob/master/doc/config.md.
func (r *Rumprun) CommandString() (string, error) {
	cmdJSON, err := json.Marshal(RumprunCmd{CmdLine: r.Command})
	if err != nil {
		return "", fmt.Errorf("could not marshal cmdline: %v", err)
	}
	envJSONString := ""
	for i, eVar := range r.Envs {
		oneVarJSON, err := json.Marshal(RumprunEnv{Env: eVar})
		if err != nil {
			return "", fmt.Errorf("could not marshal environment variable: %v", err)
		}
		if i != 0 {
			envJSONString += ","
		}
		oneVarJSONString := string(oneVarJSON)
		oneVarJSONString = strings.TrimPrefix(oneVarJSONString, "{")
		oneVarJSONString = strings.TrimSuffix(oneVarJSONString, "}")
		envJSONString += oneVarJSONString
	}
	// An empty address means the guest has no network.
	netJSONString := ""
	if r.Net.Address != "" {
		netJSON, err := json.Marshal(r.Net)
		if err != nil {
			return "", err
		}
		netJSONString = "\"net\":" + string(netJSON)
	}
	finalJSONString := strings.TrimSuffix(string(cmdJSON), "}")
	if envJSONString != "" {
		finalJSONString += "," + envJSONString
	}
	if netJSONString != "" {
		finalJSONString += "," + netJSONString
	}
	finalJSONString += "}"
	return finalJSONString, nil
}

func (r *Rumprun) SupportsBlock() bool {
	return true
}

func (r *Rumprun) SupportsFS(fsType string) bool {
	switch fsType {
	case "ext2":
		return true
	default:
		return false
	}
}

func (r *Rumprun) Init(data Params) error {
	// An empty mask means no network.
	if data.Mask != "" {
		// The guest gets a /1 rather than its real prefix, so that a
		// gateway outside its subnet, as under k8s, is still on-link.
		// Why Rumprun networking needs this has not been established.
		mask, err := subnetMaskToCIDR(SubnetMask125)
		if err != nil {
			return err
		}
		r.Net.Interface = "ukvmif0"
		r.Net.Cloner = "True"
		r.Net.Type = "inet"
		r.Net.Method = "static"
		r.Net.Address = data.IP
		r.Net.Mask = fmt.Sprintf("%d", mask)
		r.Net.Gateway = data.Gateway
	} else {
		r.Net.Address = ""
	}

	r.Command = strings.Join(data.CmdLine, " ")
	r.Envs = data.EnvVars

	return nil
}

func newRumprun() *Rumprun {
	return new(Rumprun)
}
