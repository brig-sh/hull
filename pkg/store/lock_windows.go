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

import "errors"

// The store lock and the staging locks are not ported to Windows yet. The
// unix ones are flocks, which Windows does not have; the port is LockFileEx
// on the store's .lock file and an exclusive directory handle for a staging
// directory. Until it lands every lock fails with errLockNotPorted, so no
// command mutates a store without the serialization the unix build has.
var errLockNotPorted = errors.New("store locking is not ported to Windows yet")

// lockDir fails with errLockNotPorted; see above.
func lockDir(string, bool) (*StagingLock, error) {
	return nil, errLockNotPorted
}

// Close closes the directory a lock holds, if any. lockDir never returns a
// lock on Windows yet, so there is no lock to release.
func (l *StagingLock) Close() error {
	if l == nil || l.f == nil {
		return nil
	}
	f := l.f
	l.f = nil
	return f.Close()
}

// lockFile fails with errLockNotPorted; see above.
func (s *Store) lockFile() (func(), error) {
	return nil, errLockNotPorted
}
