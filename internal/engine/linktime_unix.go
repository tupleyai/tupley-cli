//go:build !windows

package engine

import "time"

// setLinkTime is only needed on Windows, where Kopia cannot do it for all links.
func setLinkTime(string, time.Time) error { return nil }
