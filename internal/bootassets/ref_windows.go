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

package bootassets

// refOS is the operating system part of the bundle's tag. boot-assets
// publishes no windows bundle, and needs none: the guest is Linux whatever
// the host, and hvi on Windows boots the same bzImage and initrd as hvi on
// Linux. So a Windows host takes the linux bundle of its architecture.
const refOS = "linux"
