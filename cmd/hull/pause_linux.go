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

package main

import (
	"context"

	"github.com/urfave/cli/v3"
)

const pausePlatform = false

// pauseAction refuses: urunc's shim has no pause that hull can use.
func pauseAction(bool) cli.ActionFunc {
	return func(context.Context, *cli.Command) error {
		return unsupportedError("shim_no_pause")
	}
}
