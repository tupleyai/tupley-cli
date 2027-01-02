//go:build !windows

package cli

import (
	"io"
	"os"
	"os/exec"
	"strconv"
	"syscall"
)

// detach lets a process outlive the hook that started it.
func detach(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }

// alertDescriptor returns the descriptor that the hook command opened for the line
// to the agent, or nil. The shell passes it as TUPLEY_ALERT_FD=3 ... 3>&1.
func alertDescriptor() io.WriteCloser {
	fd, err := strconv.Atoi(os.Getenv("TUPLEY_ALERT_FD"))
	if err != nil || fd < 3 {
		return nil
	}
	syscall.CloseOnExec(fd) // git must not keep it open
	return os.NewFile(uintptr(fd), "alert")
}
