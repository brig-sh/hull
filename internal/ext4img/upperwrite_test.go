package ext4img

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestExt4UpperAcceptsWrites has libext2fs allocate inodes and blocks in
// the filesystem, including in groups that were uninitialised, and checks
// that the counters and bitmaps we wrote agree with what it does.
func TestExt4UpperAcceptsWrites(t *testing.T) {
	tool(t, "e2fsck")
	dbg := tool(t, "debugfs")
	dir := t.TempDir()
	img := filepath.Join(dir, "u.ext4")
	if err := FormatUpper(img, 300*mib, fixedUpper); err != nil {
		t.Fatal(err)
	}
	big := filepath.Join(dir, "big")
	body := strings.Repeat("0123456789abcdef", 6<<20) // 96 MiB: spans groups
	if err := os.WriteFile(big, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	small := filepath.Join(dir, "small")
	if err := os.WriteFile(small, []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	script := strings.Join([]string{
		"mkdir /d", "mkdir /d/e", "write " + small + " /d/e/small", "write " + big + " /big",
		"symlink /ln /d/e/small", "mknod pipe p", "mkdir /d2",
	}, "\n") + "\n"
	cmdFile := filepath.Join(dir, "cmds")
	if err := os.WriteFile(cmdFile, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, code := run(t, dbg, "-w", "-f", cmdFile, img); code != 0 {
		t.Fatalf("debugfs -w exited %d: %s", code, out)
	}
	fsck(t, img)
	e := openExt(t, img)
	if got := e.read("/d/e/small"); got != "hello\n" {
		t.Errorf("/d/e/small = %q", got)
	}
	if s := e.stat("/big"); s.size != 96*mib {
		t.Errorf("/big is %d bytes", s.size)
	}
}
