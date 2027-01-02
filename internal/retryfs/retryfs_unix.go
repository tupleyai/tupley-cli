//go:build !windows

package retryfs

import "os"

// Rename is os.Rename. Here it replaces a file that somebody has open.
func Rename(from, to string) error { return os.Rename(from, to) }

// ReadFile is os.ReadFile.
func ReadFile(name string) ([]byte, error) { return os.ReadFile(name) }
