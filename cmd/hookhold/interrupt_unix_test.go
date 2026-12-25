//go:build unix

package main_test

import (
	"os"
	"os/exec"
)

func prepare(*exec.Cmd) {}

func interrupt(process *os.Process) error {
	return process.Signal(os.Interrupt) //nolint:wrapcheck // the caller stops at any error
}
