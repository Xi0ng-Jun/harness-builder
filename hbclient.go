package main

import (
	"fmt"
	"os"
	"path/filepath"

	"harness-builder/internal/hbclient"
)

// hbMain dispatches to the native hb developer client when invoked as "hb",
// or to the original developer command recorded in base.json as "hb-base".
func hbMain() (int, bool) {
	switch filepath.Base(os.Args[0]) {
	case "hb":
		return hbclient.Main(os.Args[1:], os.Stdin, os.Stdout, os.Stderr, os.Environ()), true
	case "hb-base":
		if err := hbclient.Base(os.Environ()); err != nil {
			fmt.Fprintln(os.Stderr, "hb-base:", err)
			return 1, true
		}
		return 0, true
	}
	return 0, false
}
