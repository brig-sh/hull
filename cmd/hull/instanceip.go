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

import "github.com/brig-sh/hull/pkg/store"

// recordInstanceIP re-reads the instance state and stores the discovered IP.
// Re-reading (instead of writing a captured copy) avoids clobbering status
// changes made concurrently, e.g. a foreground run marking the instance
// stopped while the discovery goroutine completes.
func recordInstanceIP(s *store.Store, instanceName, ip string) {
	state, err := s.GetInstance(instanceName)
	if err != nil {
		return
	}
	state.IP = ip
	if err := s.SaveInstance(state); err != nil {
		log.WithError(err).Debug("failed to record instance IP")
		return
	}
	log.Debugf("Instance %s has IP %s", instanceName, ip)
}
