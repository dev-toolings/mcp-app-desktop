//go:build !windows

package desktop

import "os"

// removeAll is os.RemoveAll, which removes a symbolic link without
// following it.
func removeAll(path string) error { return os.RemoveAll(path) }
