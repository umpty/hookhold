// Package assert keeps the tests short.
package assert

import (
	"errors"
	"io"
	"net"
	"os"
	"reflect"
	"strings"
	"testing"
)

// OK stops the test on an error.
func OK(tb testing.TB, err error) {
	tb.Helper()

	if err != nil {
		tb.Fatal(err)
	}
}

// Must takes the results of a call apart and stops the test on an error.
func Must[T any](value T, err error) func(testing.TB) T {
	return func(tb testing.TB) T {
		tb.Helper()
		OK(tb, err)

		return value
	}
}

// Equal compares two values deeply.
func Equal[T any](tb testing.TB, what string, got, want T) {
	tb.Helper()

	if !reflect.DeepEqual(got, want) {
		tb.Errorf("%s: %+v, want %+v", what, got, want)
	}
}

// True checks a condition.
func True(tb testing.TB, what string, holds bool) { //nolint:revive // the condition is what it is about
	tb.Helper()

	if !holds {
		tb.Errorf("not so: %s", what)
	}
}

// Is checks that an error is a certain one.
func Is(tb testing.TB, what string, err, want error) {
	tb.Helper()

	if !errors.Is(err, want) {
		tb.Errorf("%s: error %v, want %v", what, err, want)
	}
}

// Contains looks for texts in a text.
func Contains(tb testing.TB, text string, parts ...string) {
	tb.Helper()

	for _, part := range parts {
		if !strings.Contains(text, part) {
			tb.Errorf("%q is missing in\n%s", part, text)
		}
	}
}

// Lacks checks that texts are not in a text.
func Lacks(tb testing.TB, text string, parts ...string) {
	tb.Helper()

	for _, part := range parts {
		if strings.Contains(text, part) {
			tb.Errorf("%q is in\n%s", part, text)
		}
	}
}

// Close closes something that may be closed already.
func Close(tb testing.TB, closer io.Closer) {
	tb.Helper()

	if err := closer.Close(); err != nil && !errors.Is(err, net.ErrClosed) && !errors.Is(err, os.ErrClosed) {
		tb.Errorf("close: %v", err)
	}
}
