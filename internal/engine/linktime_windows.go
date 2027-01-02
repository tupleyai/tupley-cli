package engine

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows"
)

// setLinkTime sets the modification time of a symlink itself, be it one for files or
// one for directories.
func setLinkTime(name string, at time.Time) error {
	fail := func(err error) error { return &os.PathError{Op: "set time", Path: name, Err: err} }
	long := name
	if len(name) > 240 && filepath.IsAbs(name) && !strings.HasPrefix(name, `\\`) {
		long = `\\?\` + filepath.Clean(name) // the form without a length limit
	}
	p, err := windows.UTF16PtrFromString(long)
	if err != nil {
		return fail(err)
	}
	h, err := windows.CreateFile(p, windows.FILE_WRITE_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return fail(err)
	}
	defer windows.CloseHandle(h)
	t := windows.NsecToFiletime(at.UnixNano())
	if err := windows.SetFileTime(h, nil, &t, &t); err != nil {
		return fail(err)
	}
	return nil
}
