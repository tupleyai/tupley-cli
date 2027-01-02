// Package flock takes an exclusive lock on an open file. The kernel drops the lock
// when the file is closed or the process dies.
package flock

import "errors"

// ErrBusy means that another process holds the lock.
var ErrBusy = errors.New("file is locked by another process")
