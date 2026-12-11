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

package bootassets

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
)

// BundleInfoName is the file in a boot-assets bundle that gives its version
// and capabilities. It sits in the same directory as the kernel and initrd.
const BundleInfoName = "bundle.json"

// CapabilityRlimits says the bundle's urunit sets the RLIMIT records of
// urunit.conf (using hull run --ulimit).
const CapabilityRlimits = "rlimits"

// ErrNoBundleInfo means there is no bundle.json beside the assets.
var ErrNoBundleInfo = errors.New("no " + BundleInfoName + " beside the boot assets")

// bundleInfo is the part of bundle.json hull reads.
type bundleInfo struct {
	Version      string   `json:"version"`
	Capabilities []string `json:"capabilities"`
}

// HasCapability reports whether the bundle.json in dir lists capability, and
// the bundle's version for messages. It returns ErrNoBundleInfo when dir has
// no bundle.json.
func HasCapability(dir, capability string) (bool, string, error) {
	b, err := os.ReadFile(filepath.Join(dir, BundleInfoName))
	if errors.Is(err, os.ErrNotExist) {
		return false, "", ErrNoBundleInfo
	}
	if err != nil {
		return false, "", fmt.Errorf("read %s: %w", filepath.Join(dir, BundleInfoName), err)
	}
	var info bundleInfo
	if err := json.Unmarshal(b, &info); err != nil {
		return false, "", fmt.Errorf("parse %s: %w", filepath.Join(dir, BundleInfoName), err)
	}
	return slices.Contains(info.Capabilities, capability), info.Version, nil
}
