package main

import (
	"os"
	"os/exec"
	"slices"
)

const guardedEnv = "TUPLEY_HOOK_GUARDED"

// guardHook runs a hook save in a second process and answers for it. Both agents
// read exit code 2 as "block", and that is also what a crashed Go program returns. On
// other systems the hook command ends in `|| exit 1`; a Windows hook has no shell to
// say that, so the program says it itself.
func guardHook(args []string) (code int, done bool) {
	if len(args) == 0 || args[0] != "save" || !slices.Contains(args, "--hook") || os.Getenv(guardedEnv) != "" {
		return 0, false
	}
	bin, err := os.Executable()
	if err != nil {
		return 0, false
	}
	cmd := exec.Command(bin, args...)
	cmd.Env = append(os.Environ(), guardedEnv+"=1")
	cmd.Stdin, cmd.Stdout = os.Stdin, os.Stdout
	if cmd.Run() != nil {
		return 1, true
	}
	return 0, true
}
