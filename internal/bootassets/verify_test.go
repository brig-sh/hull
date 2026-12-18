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

package bootassets

import (
	"context"
	"errors"
	"testing"
	"time"
)

const testDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

// stubCosign replaces the two seams the checker runs through, so the whole
// decision table can be driven on a host with or without a real cosign.
func stubCosign(t *testing.T, found bool, out string, err error) {
	t.Helper()
	oldLook, oldRun := verifyLookPath, verifyRun
	t.Cleanup(func() { verifyLookPath, verifyRun = oldLook, oldRun })
	verifyLookPath = func(string) (string, error) {
		if !found {
			return "", errors.New("exec: \"cosign\": executable file not found in $PATH")
		}
		return "/usr/local/bin/cosign", nil
	}
	verifyRun = func(context.Context, string, ...string) (string, error) { return out, err }
}

func testPolicy() VerifyPolicy {
	p := DefaultVerifyPolicy()
	p.Timeout = time.Second
	return p
}

// TestVerifyBundleVerifiesAPublishedBundle is the control. Without it, a
// checker that refused everything would look like it was catching something.
func TestVerifyBundleVerifiesAPublishedBundle(t *testing.T) {
	stubCosign(t, true, "Verification for ghcr.io/brig-sh/boot-assets...\n", nil)
	res := testPolicy().VerifyBundle(t.Context(), DefaultRepo+":darwin-arm64", testDigest)
	if res.Outcome != BundleVerified {
		t.Fatalf("outcome = %v, want BundleVerified (%s)", res.Outcome, res.Message())
	}
	if res.Digest != testDigest {
		t.Fatalf("Digest = %q, want the digest that was checked", res.Digest)
	}
	for _, mode := range []VerifyMode{VerifyOff, VerifyWarn, VerifyRequire} {
		if err := res.Err(mode); err != nil {
			t.Errorf("a verified bundle should pass under %s, got: %v", mode, err)
		}
	}
}

// TestVerifyBundleChecksTheDigestNotTheTag: the tag is what we asked for, the
// digest is what we got. If cosign were pointed at the tag, a tag that moved
// between the pull and the check would be verified while a different bundle
// sat on disk.
func TestVerifyBundleChecksTheDigestNotTheTag(t *testing.T) {
	var subject string
	oldLook, oldRun := verifyLookPath, verifyRun
	t.Cleanup(func() { verifyLookPath, verifyRun = oldLook, oldRun })
	verifyLookPath = func(string) (string, error) { return "/usr/local/bin/cosign", nil }
	verifyRun = func(_ context.Context, _ string, args ...string) (string, error) {
		subject = args[len(args)-1]
		return "", nil
	}
	testPolicy().VerifyBundle(t.Context(), DefaultRepo+":darwin-arm64", testDigest)
	if subject != DefaultRepo+"@"+testDigest {
		t.Fatalf("cosign was pointed at %q, want the digest-pinned reference", subject)
	}
}

// TestVerifyBundleSkipsARepositoryWeDoNotPublish. There is no signature of ours
// on somebody else's bundle, so there is nothing here to check -- checkRef is
// what decides whether such a bundle is fetched at all.
func TestVerifyBundleSkipsARepositoryWeDoNotPublish(t *testing.T) {
	stubCosign(t, true, "", errors.New("cosign should not have been run"))
	res := testPolicy().VerifyBundle(t.Context(), "ghcr.io/somebody-else/hull-assets:darwin-arm64", testDigest)
	if res.Outcome != BundleNotOurs {
		t.Fatalf("outcome = %v, want BundleNotOurs (%s)", res.Outcome, res.Message())
	}
}

// TestParseVerifyModeFallsBackToTheSafeSetting. The failure mode of a typo here
// is invisible -- everything still boots, unverified -- so anything we do not
// recognise lands on warn rather than off.
func TestParseVerifyModeFallsBackToTheSafeSetting(t *testing.T) {
	for _, s := range []string{"off", "none", "0", " OFF "} {
		if got := ParseVerifyMode(s); got != VerifyOff {
			t.Errorf("ParseVerifyMode(%q) = %q, want off", s, got)
		}
	}
	for _, s := range []string{"require", "strict", "REQUIRE"} {
		if got := ParseVerifyMode(s); got != VerifyRequire {
			t.Errorf("ParseVerifyMode(%q) = %q, want require", s, got)
		}
	}
	for _, s := range []string{"", "warn", "of", "false", "no", "yes", "disabled"} {
		if got := ParseVerifyMode(s); got != VerifyWarn {
			t.Errorf("ParseVerifyMode(%q) = %q, want warn: a malformed value must not "+
				"be the thing that turns the check off", s, got)
		}
	}
}

// TestVerifyModeFromEnvReadsTheSetting keeps the environment variable wired to
// the mode, since that is the only way anybody changes it.
func TestVerifyModeFromEnvReadsTheSetting(t *testing.T) {
	t.Setenv(VerifyModeEnv, "")
	if got := VerifyModeFromEnv(); got != VerifyWarn {
		t.Fatalf("default mode = %q, want warn", got)
	}
	t.Setenv(VerifyModeEnv, "require")
	if got := VerifyModeFromEnv(); got != VerifyRequire {
		t.Fatalf("HULL_VERIFY=require gave %q", got)
	}
	t.Setenv(VerifyModeEnv, "off")
	if got := VerifyModeFromEnv(); got != VerifyOff {
		t.Fatalf("HULL_VERIFY=off gave %q", got)
	}
}
