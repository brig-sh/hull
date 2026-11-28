//go:build !windows

package ext4img

import "os"

// setSparse is where Windows marks the file sparse. A truncated file is
// sparse on every file system hull stores images on under unix, so there
// is nothing to do before the size is set.
func setSparse(*os.File) error { return nil }
