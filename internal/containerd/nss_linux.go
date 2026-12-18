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

//go:build linux

package containerd

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

// The Linux hull is built without cgo, so os/user reads /etc/passwd alone
// and never sees a user the name service switch serves from SSSD or LDAP.
// hull asks getent(1), which goes through the switch as libc does, and reads
// /etc/passwd itself only where there is no getent.

// PasswdEntry is one user of the passwd database.
type PasswdEntry struct {
	Name     string
	UID, GID uint32
	Home     string
}

// GetentPath and PasswdPath are the program and the file the passwd database
// is read through. Variables, so a test stubs getent or gives a database of
// its own.
var (
	GetentPath = "/usr/bin/getent"
	PasswdPath = "/etc/passwd"
)

// errNoGetent is a host without getent at GetentPath.
var errNoGetent = errors.New("no getent")

// getent runs getent passwd with keys and returns its output. Exit status 2
// is getent's "not found", which is no entries rather than an error.
func getent(keys ...string) ([]byte, error) {
	if _, err := os.Stat(GetentPath); err != nil {
		return nil, errNoGetent
	}
	cmd := exec.Command(GetentPath, append([]string{"passwd"}, keys...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 2 {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%s passwd: %w %s", GetentPath, err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// parsePasswd reads the entries of passwd(5) lines, skipping comments and
// lines it cannot read.
func parsePasswd(data []byte) []PasswdEntry {
	var out []PasswdEntry
	for line := range strings.SplitSeq(string(data), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Split(line, ":")
		if len(f) < 7 {
			continue
		}
		uid, err := strconv.ParseUint(f[2], 10, 32)
		if err != nil {
			continue
		}
		gid, err := strconv.ParseUint(f[3], 10, 32)
		if err != nil {
			continue
		}
		out = append(out, PasswdEntry{Name: f[0], UID: uint32(uid), GID: uint32(gid), Home: f[5]})
	}
	return out
}

// lookupPasswd returns the entry for key, a name or a decimal uid, and
// whether there is one: through getent, or from PasswdPath when there is no
// getent or it fails.
func lookupPasswd(key string, match func(PasswdEntry) bool) (PasswdEntry, bool, error) {
	out, gerr := getent(key)
	if gerr == nil {
		for _, e := range parsePasswd(out) {
			if match(e) {
				return e, true, nil
			}
		}
		return PasswdEntry{}, false, nil
	}
	data, err := os.ReadFile(PasswdPath)
	if err != nil {
		return PasswdEntry{}, false, errors.Join(gerr, err)
	}
	for _, e := range parsePasswd(data) {
		if match(e) {
			return e, true, nil
		}
	}
	return PasswdEntry{}, false, nil
}

// LookupUID returns the passwd entry of uid, and whether the database has
// one.
func LookupUID(uid uint32) (PasswdEntry, bool, error) {
	return lookupPasswd(strconv.FormatUint(uint64(uid), 10), func(e PasswdEntry) bool { return e.UID == uid })
}

// LookupName returns the passwd entry of the user name, and whether the
// database has one.
func LookupName(name string) (PasswdEntry, bool, error) {
	if name == "" || strings.ContainsAny(name, ":\n") {
		return PasswdEntry{}, false, nil
	}
	return lookupPasswd(name, func(e PasswdEntry) bool { return e.Name == name })
}

// PasswdEntries lists the passwd database: every entry getent passwd
// enumerates, and every entry of PasswdPath. A source of users that does not
// enumerate, as SSSD by default, lists none of its users here; look them up
// by name or uid. It is an error when neither source can be read.
func PasswdEntries() ([]PasswdEntry, error) {
	var out []PasswdEntry
	enumerated, gerr := getent()
	out = append(out, parsePasswd(enumerated)...)
	data, ferr := os.ReadFile(PasswdPath)
	out = append(out, parsePasswd(data)...)
	if ferr != nil && gerr != nil {
		return nil, fmt.Errorf("read the passwd database: %w", errors.Join(gerr, ferr))
	}
	return out, nil
}
