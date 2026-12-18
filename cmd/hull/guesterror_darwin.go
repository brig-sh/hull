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

//go:build darwin

package main

// sanitizeGuestError makes an error safe to print when its message may carry
// guest-chosen bytes.
//
// Wrapping rather than reformatting keeps errors.Is and errors.As working for
// callers that check the class, while what reaches the terminal is filtered.
func sanitizeGuestError(err error) error {
	if err == nil {
		return nil
	}
	return sanitizedError{err}
}

type sanitizedError struct{ err error }

func (e sanitizedError) Error() string { return sanitizeGuestText(e.err.Error()) }
func (e sanitizedError) Unwrap() error { return e.err }
