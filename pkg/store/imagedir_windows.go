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

package store

import (
	"regexp"
	"strings"
)

// A ':' is not legal in an NTFS name: `sha256:<hex>` would open the stream
// `<hex>` of a file called `sha256`, and `sha256:<hex>.tmp-1` another one.
// On Windows the directory is `sha256-<hex>`. The algorithm name matches
// [a-z0-9]+ (see imageDigestPattern), so the first '-' is always the
// separator and the mapping is reversible.

// imageDirPattern is what imageDirName produces.
var imageDirPattern = regexp.MustCompile(`^[a-z0-9]+-[a-f0-9]{32,128}$`)

// imageDirName is the directory an image digest is kept in under images/.
func imageDirName(digest string) string {
	return strings.Replace(digest, ":", "-", 1)
}

// imageDigestFromDirName is the inverse of imageDirName. A name that is not
// one of its outputs is returned unchanged, so a stray directory keeps the
// name it has and fails digest validation where it is used.
func imageDigestFromDirName(name string) string {
	if !imageDirPattern.MatchString(name) {
		return name
	}
	return strings.Replace(name, "-", ":", 1)
}
