package main

import (
	"os"
	"path/filepath"

	"harness-builder/internal/hbclient"
)

// hbMain dispatches to the native hb developer client when invoked as "hb".
func hbMain() (int, bool) {
	if filepath.Base(os.Args[0]) != "hb" {
		return 0, false
	}
	return hbclient.Main(os.Args[1:], os.Stdin, os.Stdout, os.Stderr, os.Environ()), true
}
