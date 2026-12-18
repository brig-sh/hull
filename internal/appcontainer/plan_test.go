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

package appcontainer

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestProfileNameIsStableShortAndPerStore(t *testing.T) {
	a := ProfileName(`C:\Users\me\AppData\Local\hull\store`, "box", "n1")
	if a != ProfileName(`c:\users\me\appdata\local\HULL\store\`, "box", "n1") {
		t.Errorf("the same store spelled another way named another profile")
	}
	if !strings.HasPrefix(a, "hull.box.") || len(a) != len("hull.box.")+8 {
		t.Errorf("ProfileName = %q, want hull.box.<8 hex>", a)
	}
	if a == ProfileName(`C:\Users\me\AppData\Local\hull\store`, "box", "n2") {
		t.Error("two runs of one name share a profile, so a SID")
	}
	if a == ProfileName(`D:\other`, "box", "n1") {
		t.Error("two stores share the profile of an instance name")
	}
	long1 := ProfileName(`C:\s`, strings.Repeat("a", 200)+"1", "n")
	long2 := ProfileName(`C:\s`, strings.Repeat("a", 200)+"2", "n")
	if len(long1) > maxNameLen || len(long2) > maxNameLen {
		t.Errorf("a long id gave %d and %d characters, want at most %d", len(long1), len(long2), maxNameLen)
	}
	if long1 == long2 {
		t.Error("two long ids that differ past the cut share a profile")
	}
}

func TestPathHelpers(t *testing.T) {
	for _, tc := range []struct {
		p           string
		abs, root   bool
		clean, dirp string
	}{
		{`C:\`, true, true, `C:\`, `C:\`},
		{`c:/x/./y/`, true, false, `c:\x\y`, `c:\x`},
		{`C:x`, false, false, `C:\x`, `C:\`},
		{`\\srv\share`, true, true, `\\srv\share\`, `\\srv\share\`},
		{`\\srv\share\d\f.exe`, true, false, `\\srv\share\d\f.exe`, `\\srv\share\d`},
		{`relative\p`, false, false, `\relative\p`, `\relative`},
	} {
		if got := IsAbs(tc.p); got != tc.abs {
			t.Errorf("IsAbs(%q) = %v", tc.p, got)
		}
		if tc.abs {
			if got := IsDriveRoot(tc.p); got != tc.root {
				t.Errorf("IsDriveRoot(%q) = %v", tc.p, got)
			}
			if got := Clean(tc.p); got != tc.clean {
				t.Errorf("Clean(%q) = %q, want %q", tc.p, got, tc.clean)
			}
			if got := Dir(tc.p); got != tc.dirp {
				t.Errorf("Dir(%q) = %q, want %q", tc.p, got, tc.dirp)
			}
		}
	}
	if !SamePath(`C:\Users\Me`, `c:/users/me/`) {
		t.Error("SamePath is not blind to case and separators")
	}
	if !Under(`C:\Users`, `c:\users\me\x`) || Under(`C:\Users`, `C:\Users`) || Under(`C:\Users`, `C:\UsersX\a`) {
		t.Error("Under is wrong at the edges")
	}
	if Under(`C:\a`, `D:\a\b`) {
		t.Error("Under crossed drives")
	}
}

func baseInput() PlanInput {
	return PlanInput{
		StoreRoot: `C:\Users\me\AppData\Local\hull\store`,
		Profiles:  []string{`C:\Users\me`},
		Image:     `C:\Users\me\AppData\Local\hull\store\images\sha256-ab\rootfs`,
		Home:      `C:\Users\me\AppData\Local\hull\store\instances\box\home`,
		Tmp:       `C:\Users\me\AppData\Local\hull\store\instances\box\tmp`,
		Bin:       `C:\Users\me\AppData\Local\hull\store\instances\box\bin`,
	}
}

func TestPlanGrantsWhatTheInstanceUses(t *testing.T) {
	// The store is under the profile here, as it is by default. The plan
	// still grants inside it; it is the profile root itself, and the store
	// root, that are never granted.
	in := baseInput()
	in.Profiles = []string{`C:\Users\other`}
	in.Volumes = []Volume{{Path: `D:\work`}, {Path: `D:\ref`, ReadOnly: true}}
	in.HostBinary = `D:\tools\agent.exe`
	got, err := Plan(in)
	if err != nil {
		t.Fatal(err)
	}
	want := []Grant{
		{in.Image, Read},
		{`D:\tools`, Read},
		{in.Bin, Read},
		{in.Home, Modify},
		{in.Tmp, Modify},
		{`D:\work`, Modify},
		{`D:\ref`, Read},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Plan =\n%v\nwant\n%v", got, want)
	}
	for _, g := range got {
		back, err := ParseGrant(g.Record())
		if err != nil || back != g {
			t.Errorf("ParseGrant(%q) = %v, %v", g.Record(), back, err)
		}
	}
}

func TestPlanRefuses(t *testing.T) {
	for name, mutate := range map[string]func(*PlanInput){
		"a drive root volume":          func(in *PlanInput) { in.Volumes = []Volume{{Path: `D:\`}} },
		"a share root volume":          func(in *PlanInput) { in.Volumes = []Volume{{Path: `\\srv\share`, ReadOnly: true}} },
		"the profile root":             func(in *PlanInput) { in.Volumes = []Volume{{Path: `c:\users\ME`}} },
		"a volume holding the profile": func(in *PlanInput) { in.Volumes = []Volume{{Path: `C:\Users`, ReadOnly: true}} },
		"the store":                    func(in *PlanInput) { in.Volumes = []Volume{{Path: in.StoreRoot, ReadOnly: true}} },
		"a volume in the store":        func(in *PlanInput) { in.Volumes = []Volume{{Path: in.StoreRoot + `\images`}} },
		"a volume both ro and rw": func(in *PlanInput) {
			in.Volumes = []Volume{{Path: `D:\w`}, {Path: `d:\W`, ReadOnly: true}}
		},
		"a binary in a writable volume": func(in *PlanInput) {
			in.Volumes = []Volume{{Path: `D:\w`}}
			in.HostBinary = `D:\w\bin\agent.exe`
		},
		"a binary in the store":        func(in *PlanInput) { in.HostBinary = in.StoreRoot + `\x.exe` },
		"a binary on a drive root":     func(in *PlanInput) { in.HostBinary = `D:\agent.exe` },
		"a binary in the profile root": func(in *PlanInput) { in.HostBinary = `C:\Users\me\agent.exe` },
		"a relative store":             func(in *PlanInput) { in.StoreRoot = `.hull` },
		"a relative volume":            func(in *PlanInput) { in.Volumes = []Volume{{Path: `work`}} },
		"a home outside the store":     func(in *PlanInput) { in.Home = `D:\home` },
	} {
		t.Run(name, func(t *testing.T) {
			in := baseInput()
			if name == "a binary in the profile root" || name == "a volume holding the profile" || name == "the profile root" {
				in.StoreRoot = `D:\store`
				in.Image, in.Home, in.Tmp, in.Bin = `D:\store\i\rootfs`, `D:\store\h`, `D:\store\t`, `D:\store\b`
			}
			mutate(&in)
			if _, err := Plan(in); !errors.Is(err, ErrRefused) {
				t.Fatalf("Plan = %v, want ErrRefused", err)
			}
		})
	}
}

func TestPlanAllowsAReadOnlyVolumeHoldingTheBinary(t *testing.T) {
	in := baseInput()
	in.Profiles = nil
	in.Volumes = []Volume{{Path: `D:\tools`, ReadOnly: true}}
	in.HostBinary = `D:\tools\agent.exe`
	got, err := Plan(in)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, g := range got {
		if SamePath(g.Path, `D:\tools`) {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("D:\\tools granted %d times in %v, want once", n, got)
	}
}

func TestPlanRefusesAReadOnlyVolumeInsideAWritableOne(t *testing.T) {
	in := PlanInput{StoreRoot: `C:\s`, Volumes: []Volume{{Path: `C:\work`}, {Path: `C:\work\secrets`, ReadOnly: true}}}
	if _, err := Plan(in); !errors.Is(err, ErrRefused) {
		t.Errorf("Plan with ro inside rw = %v, want ErrRefused", err)
	}
	in.Volumes = []Volume{{Path: `C:\work`, ReadOnly: true}, {Path: `C:\work\out`}}
	if _, err := Plan(in); err != nil {
		t.Errorf("Plan with rw inside ro = %v, want none", err)
	}
}
