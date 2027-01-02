package retryfs

import (
	"errors"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

// patience is how long another process may keep a file before it counts as an error.
const patience = time.Second

func retry(do func() error) error {
	start := time.Now()
	for wait := time.Millisecond; ; wait *= 2 {
		err := do()
		busy := errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_SHARING_VIOLATION)
		if !busy || time.Since(start)+wait > patience {
			return err
		}
		time.Sleep(wait)
	}
}

// Rename is os.Rename, but waits a moment for others to close the target.
func Rename(from, to string) error {
	return retry(func() error { return os.Rename(from, to) })
}

// ReadFile is os.ReadFile, but waits a moment for a Rename over the file to end.
func ReadFile(name string) (b []byte, err error) {
	err = retry(func() error {
		b, err = os.ReadFile(name)
		return err
	})
	return b, err
}

// Remove is os.Remove, but waits a moment for others to close the file.
func Remove(name string) error {
	return retry(func() error { return os.Remove(name) })
}
