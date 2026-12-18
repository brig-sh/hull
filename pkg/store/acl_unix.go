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

//go:build !windows

package store

import (
	"fmt"
	"os"
)

// ensureRoot creates the store root, and the parents it is missing, mode
// 0700.
func ensureRoot(root string) error {
	return os.MkdirAll(root, 0700)
}

// ensureStoreDir creates one of the directories directly under the store
// root, mode 0700.
func ensureStoreDir(dir string) error {
	return os.MkdirAll(dir, 0700)
}

// MkdirOwnerOnly creates path, and the parents it is missing, readable by
// its owner alone, and fails if what is there is wider than that.
func MkdirOwnerOnly(path string) error {
	if err := os.MkdirAll(path, 0700); err != nil {
		return err
	}
	return VerifyOwnerOnly(path)
}

// VerifyOwnerOnly reports an error unless path is a directory that nobody
// but its owner can enter: no group or other permission bits.
func VerifyOwnerOnly(path string) error {
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", path)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%s is mode %04o: it must not be accessible by group or other", path, fi.Mode().Perm())
	}
	return nil
}
