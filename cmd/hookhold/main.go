// Command hookhold prints a greeting.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"
	"runtime/debug"
	"syscall"

	"github.com/umpty/hookhold/internal/greet"
)

const (
	exitFailure = 1
	exitUsage   = 2
)

const usage = "usage: hookhold [--help | --version]\n"

const help = usage + `
  -h, --help  print this help
  --version   print the version

Exit codes: 0 success, 1 failure, 2 wrong usage

Example: hookhold
`

var errArgument = errors.New("unexpected argument")

func main() {
	text, err := respond(os.Args[1:])
	if err != nil {
		fmt.Fprintf(os.Stderr, "hookhold: %v\n%s", err, usage)
		os.Exit(exitUsage)
	}

	if _, err := os.Stdout.WriteString(text); err != nil && !closedPipe(err) {
		fmt.Fprintf(os.Stderr, "hookhold: %v\n", err)
		os.Exit(exitFailure)
	}
}

func respond(arguments []string) (string, error) {
	flags := flag.NewFlagSet("hookhold", flag.ContinueOnError)
	flags.SetOutput(io.Discard)

	showVersion := flags.Bool("version", false, "")

	if err := flags.Parse(arguments); errors.Is(err, flag.ErrHelp) {
		return help, nil
	} else if err != nil {
		return "", fmt.Errorf("arguments: %w", err)
	}

	if flags.NArg() > 0 {
		return "", fmt.Errorf("%w: %s", errArgument, flags.Arg(0))
	}

	if *showVersion {
		return "hookhold " + version() + "\n", nil
	}

	return greet.Greet("world") + "\n", nil
}

// version returns the tag the program was built from.
func version() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}

	return info.Main.Version
}

// closedPipe reports whether err says that the reader of the output is gone.
// On Unix the runtime ends the program with SIGPIPE before a write returns.
func closedPipe(err error) bool {
	const brokenPipe, noData = syscall.Errno(109), syscall.Errno(232)

	return runtime.GOOS == "windows" && (errors.Is(err, brokenPipe) || errors.Is(err, noData))
}
