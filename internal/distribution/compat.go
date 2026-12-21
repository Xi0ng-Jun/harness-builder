//go:build hb_compat

package distribution

import (
	"errors"
	"os"
	"path/filepath"
)

// Only the transitional package can select the compatibility engine. A copy
// without its runtime directory must still run the standalone parity tests.
func Python() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	dir := filepath.Join(filepath.Dir(exe), "runtime")
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return ""
	}
	return filepath.Join(dir, "bin/python3")
}
