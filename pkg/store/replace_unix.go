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

import "os"

// readFileRetry is os.ReadFile. On unix a file being replaced by a rename is
// always readable, as either its old or its new content.
func readFileRetry(path string) ([]byte, error) {
	return os.ReadFile(path)
}

// renameRetry renames oldpath to newpath. On unix a rename is atomic and an
// open file below a directory cannot make it fail, so it is os.Rename.
func renameRetry(oldpath, newpath string) error {
	return os.Rename(oldpath, newpath)
}
