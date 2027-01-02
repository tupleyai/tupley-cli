package engine

import (
	"errors"

	"golang.org/x/sys/windows"
)

// refused says why Windows cannot create a file or a link that is fine elsewhere, or ""
// if the error is about something else.
func refused(err error) string {
	switch {
	case errors.Is(err, windows.ERROR_PRIVILEGE_NOT_HELD):
		return "it is a link, and Windows needs Developer Mode or an administrator to create links"
	case errors.Is(err, windows.ERROR_INVALID_NAME):
		return "Windows does not allow the name"
	}
	return ""
}
