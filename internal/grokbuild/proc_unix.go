//go:build !windows

package grokbuild

import (
	"os"
	"os/exec"
	"syscall"
)

func hideWindow(*exec.Cmd) {}

func terminate(p *os.Process) error { return p.Signal(syscall.SIGTERM) }
