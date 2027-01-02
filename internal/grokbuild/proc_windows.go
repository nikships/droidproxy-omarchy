package grokbuild

import (
	"os"
	"os/exec"
	"syscall"
)

// hideWindow keeps node.exe from opening a console window.
func hideWindow(cmd *exec.Cmd) {
	const createNoWindow = 0x08000000
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
}

// terminate ends p. Windows cannot deliver SIGTERM to a child without a
// console.
func terminate(p *os.Process) error { return p.Kill() }
