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

//go:build darwin || windows

package main

// vmmMatch is what hull can say about the pid of a record: it is the VMM the
// record describes, it is not (the process is gone, or it is another
// program), or hull cannot tell. The third answer is its own because a
// process this user cannot open is no proof that the VM ended: `stop`,
// `ps` and `rm` that read it as gone marked a running VM stopped, and
// `rm --force` deleted the directory it was still writing to.
type vmmMatch int

const (
	// vmmNotRecorded is a pid that names no process, or one that is not
	// the record's VMM.
	vmmNotRecorded vmmMatch = iota
	// vmmRecorded is a pid that is the record's VMM.
	vmmRecorded
	// vmmUnknown is a pid whose process exists and could not be examined.
	vmmUnknown
)
