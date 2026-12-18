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

package store

// RenameRetry renames oldpath to newpath the way the store's own renames
// are done: os.Rename off Windows, and on Windows a bounded retry while a
// file is open. Callers outside the package that publish a file by renaming
// it use this so they behave the same way.
func RenameRetry(oldpath, newpath string) error {
	return renameRetry(oldpath, newpath)
}
