// Package distribution reports that this build is a pure native Go binary.
package distribution

// Python always returns "" because the Python compatibility bridge has been removed.
func Python() string { return "" }
