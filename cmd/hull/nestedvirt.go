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

package main

import "fmt"

// nestedVirtRequested reports whether a run asks for nested virtualization,
// from the --nested-virt flag or HULL_NESTED_VIRT=1. The variable exists so
// a caller that drives hull, brig among them, can ask for it without a flag
// of its own: brig hands hull its whole environment. Anything but 1, 0 or
// unset is refused rather than read as off.
//
// Which monitor can give it is the platform's business: vz or hvi on
// macOS, hvi on Linux.
func nestedVirtRequested(flag bool, env string) (bool, error) {
	switch env {
	case "", "0":
	case "1":
		flag = true
	default:
		return false, fmt.Errorf("HULL_NESTED_VIRT must be 1, 0 or unset (got %q)", env)
	}
	return flag, nil
}
