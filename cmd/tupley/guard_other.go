//go:build !windows

package main

// The hook command guards itself with `|| exit 1`.
func guardHook([]string) (int, bool) { return 0, false }
