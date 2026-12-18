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

//go:build darwin || windows

package main

// imageCarriesKernel reports whether the image brought a kernel of its own, in
// which case there is nothing for the generic boot assets to do.
//
// "unikernel" is not a file name. pkg/ociclient writes it as the default for
// both keys when an image has no urunc labels at all, and the boot path below
// already treats it as "no kernel here" rather than as a path to look up in the
// rootfs. Anything else is a real, image-relative path put there by bunny.
func imageCarriesKernel(annotations map[string]string) bool {
	for _, key := range []string{
		"com.urunc.unikernel.binary",
		"com.urunc.unikernel.kernel",
	} {
		if v := annotations[key]; v != "" && v != "unikernel" {
			return true
		}
	}
	return false
}
