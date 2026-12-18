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

package ociclient

import "runtime"

// DefaultPlatform is the pull platform when the caller does not ask for
// one. The guest on Windows is a Linux VM of the host's architecture, and
// there is no Rosetta path, so it is linux/<GOARCH>.
const DefaultPlatform = "linux/" + runtime.GOARCH
