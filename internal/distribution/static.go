//go:build !hb_compat

// Package distribution determines whether the host can use a bundled engine.
package distribution

// The default build never interprets an adjacent directory as an engine.
func Python() string { return "" }
