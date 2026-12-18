//go:build windows

package main

import (
	"fmt"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// linkFreePath returns p as the system names it, with no link on its way. Go's
// EvalSymlinks does not follow an NTFS junction, and it expands 8.3 short
// names, so neither it nor a text comparison tells a link from a short name.
// Each component of p is checked for a reparse point, which a symbolic link
// and a junction both are, and the result is the long, resolved spelling.
func linkFreePath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	vol := filepath.VolumeName(abs)
	rest := strings.TrimPrefix(abs[len(vol):], `\`)
	cur := vol + `\`
	for _, c := range strings.Split(rest, `\`) {
		if c == "" {
			continue
		}
		cur = filepath.Join(cur, c)
		name, err := windows.UTF16PtrFromString(cur)
		if err != nil {
			return "", err
		}
		attrs, err := windows.GetFileAttributes(name)
		if err != nil {
			return "", err
		}
		if attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			return "", fmt.Errorf("the path goes through the link %s; give the real path", cur)
		}
	}
	return canonicalPath(abs), nil
}
