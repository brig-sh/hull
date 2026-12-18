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

import (
	"errors"

	"golang.org/x/sys/windows"
)

// transientOSErr says whether err is a connection the peer or the network
// dropped. On Windows these arrive as Winsock errors, which syscall's
// ECONNRESET and EPIPE do not match.
func transientOSErr(err error) bool {
	for _, e := range []windows.Errno{
		windows.WSAECONNRESET, windows.WSAECONNABORTED,
		windows.ERROR_NETNAME_DELETED, windows.ERROR_BROKEN_PIPE,
	} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}
