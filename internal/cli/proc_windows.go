package cli

import (
	"io"
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// detach lets a process outlive the hook that started it: no console of its own and
// no Ctrl+C from the agent's.
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS}
}

// A Windows hook command has no shell to open a descriptor: the line goes to stdout,
// which `save --hook --alert` keeps empty otherwise.
func alertDescriptor() io.WriteCloser { return nil }
