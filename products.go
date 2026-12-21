package main

import (
	"fmt"
	"os"

	"harness-builder/internal/products"
)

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
	fmt.Fprintln(os.Stderr, "hb-host:", err)
	return 1, true
}
