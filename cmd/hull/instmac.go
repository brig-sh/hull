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
	"crypto/rand"
	"errors"
	"fmt"

	"github.com/brig-sh/hull/pkg/store"
)

// generateMAC returns a random MAC (QEMU's traditional 52:54:00 prefix)
// that no other stored instance is using. Discovery is keyed by MAC, so a
// collision would make one instance silently record another's DHCP lease;
// random octets with a uniqueness check beat the previous name-hash scheme,
// whose 24-bit space made collisions consequential and undiagnosable.
func generateMAC(s *store.Store) (string, error) {
	inUse := map[string]bool{}
	if instances, err := s.ListInstances(); err == nil {
		for _, st := range instances {
			if st.MAC != "" {
				inUse[st.MAC] = true
			}
		}
	}
	for attempt := 0; attempt < 32; attempt++ {
		var b [3]byte
		if _, err := rand.Read(b[:]); err != nil {
			return "", fmt.Errorf("failed to generate MAC: %w", err)
		}
		mac := fmt.Sprintf("52:54:00:%02x:%02x:%02x", b[0], b[1], b[2])
		if !inUse[mac] {
			return mac, nil
		}
	}
	return "", errors.New("could not find an unused MAC address")
}
