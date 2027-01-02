//go:build !windows

package engine

// refused is only needed on Windows, which cannot create everything a step can have.
func refused(error) string { return "" }
