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

import (
	"testing"
	"time"
)

func TestStageDeadlineSplitsWhatIsLeft(t *testing.T) {
	now := time.Unix(1000, 0)
	deadline := now.Add(10 * time.Second)

	if got := stageDeadline(now, deadline, false); !got.Equal(deadline) {
		t.Errorf("with no second stage the guest gets the whole budget: %v, want %v", got, deadline)
	}
	if got, want := stageDeadline(now, deadline, true), now.Add(5*time.Second); !got.Equal(want) {
		t.Errorf("with a second stage the guest gets half: %v, want %v", got, want)
	}
	// A budget already spent is not stretched: the guest gets nothing more.
	late := deadline.Add(time.Second)
	if got := stageDeadline(late, deadline, true); !got.Equal(deadline) {
		t.Errorf("past the deadline: %v, want %v", got, deadline)
	}
	if got := stageDeadline(deadline, deadline, true); !got.Equal(deadline) {
		t.Errorf("at the deadline: %v, want %v", got, deadline)
	}
}
