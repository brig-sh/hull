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

package main

import (
	"github.com/brig-sh/hull/pkg/store"
	"github.com/urfave/cli/v3"
)

const assetsDirUsage = "print the boot asset directory for this store, and nothing else"

// assetsStoreDir is the store whose boot assets the assets commands act on.
func assetsStoreDir(cmd *cli.Command) string {
	return cmd.String("store-dir")
}

// prepareAssetsStore makes the store ready for `hull assets pull` to write
// into: the directory exists, with the store's layout. There is no volume
// to mount on Windows; see globalStore.
func prepareAssetsStore(storeDir string) error {
	if storeDir == "" {
		return errNoStoreDir
	}
	_, err := store.New(storeDir)
	return err
}
