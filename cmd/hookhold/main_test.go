package main_test

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
)

// One program at a time: they all write their coverage to the same file, and two at once get in each other's way.
//
//nolint:gochecknoglobals // it guards a directory that all tests share
var coverage sync.Mutex

func TestAnswersArguments(t *testing.T) {
	t.Parallel()

	const usage = "usage: hookhold "

	binary := build(t)

	for _, test := range []struct {
		name      string
		arguments []string
		code      int
		stdout    string
		stderr    string
	}{
		{name: "greeting", stdout: "hello, world\n"},
		{name: "help", arguments: []string{"--help"}, stdout: usage},
		{name: "short help", arguments: []string{"-h"}, stdout: usage},
		{name: "version", arguments: []string{"--version"}, stdout: "hookhold "},
		{name: "unknown option", arguments: []string{"--unknown"}, code: 2, stderr: usage},
		{name: "unexpected argument", arguments: []string{"unknown"}, code: 2, stderr: usage},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			var stdout, stderr strings.Builder

			command := exec.CommandContext(t.Context(), binary, test.arguments...)
			command.Stdout = &stdout
			command.Stderr = &stderr

			if got := exitCode(t, run(command)); got != test.code {
				t.Errorf("exit code = %d, want %d", got, test.code)
			}

			expect(t, "stdout", stdout.String(), test.stdout)
			expect(t, "stderr", stderr.String(), test.stderr)
		})
	}
}

func TestFailsWhenOutputCannotBeWritten(t *testing.T) {
	t.Parallel()

	readOnly, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatalf("open %s: %v", os.DevNull, err)
	}

	t.Cleanup(func() { closeFile(t, readOnly) })

	var stderr strings.Builder

	command := exec.CommandContext(t.Context(), build(t))
	command.Stdout = readOnly
	command.Stderr = &stderr

	if got := exitCode(t, run(command)); got != 1 {
		t.Errorf("exit code = %d, want 1", got)
	}

	expect(t, "stderr", stderr.String(), "hookhold: ")
}

func TestStopsQuietlyWhenOutputIsClosed(t *testing.T) {
	t.Parallel()

	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}

	t.Cleanup(func() { closeFile(t, writer) })
	closeFile(t, reader)

	var stderr strings.Builder

	command := exec.CommandContext(t.Context(), build(t))
	command.Stdout = writer
	command.Stderr = &stderr

	err = run(command)
	if runtime.GOOS == "windows" {
		if err != nil {
			t.Errorf("run: %v, want success", err)
		}
	} else if !killedBy(err, syscall.SIGPIPE) {
		t.Errorf("run: %v, want %v", err, syscall.SIGPIPE)
	}

	expect(t, "stderr", stderr.String(), "")
}

func run(command *exec.Cmd) error {
	coverage.Lock()
	defer coverage.Unlock()

	if err := command.Run(); err != nil {
		return fmt.Errorf("%s: %w", command.Path, err)
	}

	return nil
}

func expect(t *testing.T, stream, got, want string) {
	t.Helper()

	if want == "" && got != "" || !strings.Contains(got, want) {
		t.Errorf("%s = %q, want %q", stream, got, want)
	}
}

func exitCode(t *testing.T, err error) int {
	t.Helper()

	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return exit.ExitCode()
	}

	if err != nil {
		t.Fatalf("run: %v", err)
	}

	return 0
}

func killedBy(err error, signal syscall.Signal) bool {
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return false
	}

	status, ok := exit.Sys().(syscall.WaitStatus)

	return ok && status.Signaled() && status.Signal() == signal
}

func closeFile(t *testing.T, file *os.File) {
	t.Helper()

	if err := file.Close(); err != nil {
		t.Errorf("close %s: %v", file.Name(), err)
	}
}

func build(t *testing.T) string {
	t.Helper()

	binary := filepath.Join(t.TempDir(), "hookhold")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}

	arguments := []string{"build", "-o", binary}
	if os.Getenv("GOCOVERDIR") != "" {
		arguments = append(arguments, "-cover", "-covermode=atomic")
	}

	if output, err := exec.CommandContext(t.Context(), "go", arguments...).CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, output)
	}

	return binary
}
