package main

import (
	"fmt"
	"os"
	"path/filepath"

	"harness-builder/internal/products"
)

func recordLaunchFailure() {
	logs := os.Getenv("HB_LOGS")
	if logs == "" {
		return
	}
	info, err := os.Stat(logs)
	if err != nil || !info.IsDir() {
		return
	}
	const body = "{\n  \"backend\": \"trusted-native\",\n  \"isolation_passed\": false,\n  \"agent_started\": false,\n  \"launch_failed\": true\n}\n"
	f, err := os.CreateTemp(logs, ".meta-*")
	if err != nil {
		return
	}
	tmp := f.Name()
	if _, err := f.WriteString(body); err != nil {
		f.Close()
		os.Remove(tmp)
		return
	}
	_ = f.Chmod(0o600)
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return
	}
	if err := os.Rename(tmp, filepath.Join(logs, "meta.json")); err != nil {
		os.Remove(tmp)
	}
}

// productCLI handles the hidden verbs that start the external products:
//
//	hb-host _launch PRODUCT [ARGS...]           solver run, from a harness start script
//	hb-host _develop-product PRODUCT [ARGS...]  development agent
//
// On success the process is replaced by the product and never returns.
// Anything else is left to the other handlers (handled == false).
func productCLI(args []string) (int, bool) {
	if len(args) == 0 || (args[0] != "_launch" && args[0] != "_develop-product") {
		return 0, false
	}
	if len(args) < 2 {
		fmt.Fprintf(os.Stderr, "hb-host: usage: hb-host %s PRODUCT [ARGS...]\n", args[0])
		return 2, true
	}
	compute := products.Launch
	if args[0] == "_develop-product" {
		compute = products.Develop
	}
	plan, err := compute(args[1], args[2:], os.Environ())
	if err == nil {
		err = products.Exec(plan)
	}
	if args[0] == "_launch" && err != nil {
		recordLaunchFailure()
	}
	fmt.Fprintln(os.Stderr, "hb-host:", err)
	return 1, true
}
