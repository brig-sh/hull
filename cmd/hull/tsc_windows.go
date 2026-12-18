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

package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// tscKHzEnv overrides the TSC frequency hull passes the guest kernel.
const tscKHzEnv = "HULL_TSC_KHZ"

// whvCapabilityCodeProcessorClockFrequency is
// WHvCapabilityCodeProcessorClockFrequency of WinHvPlatform.h: the
// processor clock in Hz, a UINT64. It is the source hvi prints as
// "TSC <n> kHz (ProcessorClockFrequency)".
const whvCapabilityCodeProcessorClockFrequency = 0x1004

// tscLoader reads the processor clock frequency in kHz from the Windows
// Hypervisor Platform. It is a variable so a test can stand in for a
// machine where the DLL is missing or the platform reports nothing.
var tscLoader = whpProcessorClockKHz

// tscKHz is the value of the tsc_early_khz kernel parameter. A guest kernel
// on WHP cannot calibrate its TSC by itself yet, so it is told. The
// override wins, so a machine whose platform reports nothing is not stuck.
func tscKHz() (uint64, error) {
	if v := strings.TrimSpace(os.Getenv(tscKHzEnv)); v != "" {
		khz, err := strconv.ParseUint(v, 10, 64)
		if err != nil || khz == 0 {
			return 0, fmt.Errorf("%s=%q is not a frequency in kHz: want a positive integer", tscKHzEnv, v)
		}
		return khz, nil
	}
	khz, err := tscLoader()
	if err != nil {
		return 0, fmt.Errorf("cannot read the processor clock frequency to give the guest: %w. "+
			"hull needs the Windows Hypervisor Platform feature (enable it with "+
			"`Enable-WindowsOptionalFeature -Online -FeatureName HypervisorPlatform`), "+
			"or set %s to the frequency in kHz", err, tscKHzEnv)
	}
	if khz == 0 {
		return 0, fmt.Errorf("the Windows Hypervisor Platform reports a processor clock frequency of zero. "+
			"Check that the HypervisorPlatform feature is enabled, or set %s to the frequency in kHz", tscKHzEnv)
	}
	return khz, nil
}

// whpProcessorClockKHz asks WHvGetCapability for the processor clock.
func whpProcessorClockKHz() (uint64, error) {
	dll := windows.NewLazySystemDLL("WinHvPlatform.dll")
	if err := dll.Load(); err != nil {
		return 0, fmt.Errorf("load WinHvPlatform.dll: %w", err)
	}
	proc := dll.NewProc("WHvGetCapability")
	if err := proc.Find(); err != nil {
		return 0, fmt.Errorf("find WHvGetCapability in WinHvPlatform.dll: %w", err)
	}
	var hz uint64
	var written uint32
	hr, _, _ := proc.Call(whvCapabilityCodeProcessorClockFrequency,
		uintptr(unsafe.Pointer(&hz)), unsafe.Sizeof(hz), uintptr(unsafe.Pointer(&written)))
	if int32(hr) < 0 {
		return 0, fmt.Errorf("WHvGetCapability(ProcessorClockFrequency) failed: HRESULT %#x", uint32(hr))
	}
	return hz / 1000, nil
}
