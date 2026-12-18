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

package main

// proxyEnv returns the variables that point a process instance's HTTP
// clients at its gateway proxy member at proxyAddr, or nil when proxyAddr is
// empty. NO_PROXY keeps loopbackAddr, where the instance reaches its allowed
// loopback ports, and localhost off the proxy.
//
// Both spellings are set, since programs read one or the other. Callers
// append the result after the user's --env, so hull's values win.
func proxyEnv(proxyAddr, loopbackAddr string) []string {
	if proxyAddr == "" {
		return nil
	}
	proxy := "http://" + proxyAddr
	noProxy := "localhost"
	if loopbackAddr != "" {
		noProxy = loopbackAddr + ",localhost"
	}
	return []string{
		"HTTP_PROXY=" + proxy,
		"HTTPS_PROXY=" + proxy,
		"http_proxy=" + proxy,
		"https_proxy=" + proxy,
		"NO_PROXY=" + noProxy,
		"no_proxy=" + noProxy,
	}
}
