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

package bootassets

import (
	"errors"
	"os"
	"path/filepath"
)

// defaultDir is where the assets live when Dir has no store to put them
// under: %LOCALAPPDATA%\hull\assets, beside the default store. Every hull
// command on Windows has a store, so this is the answer only for a caller
// that passes none.
func defaultDir() (string, error) {
	local := os.Getenv("LOCALAPPDATA")
	if local == "" || !filepath.IsAbs(local) {
		return "", errors.New("no absolute %LOCALAPPDATA% to find the boot assets in")
	}
	return filepath.Join(local, "hull", "assets"), nil
}
