package greet_test

import (
	"testing"

	"github.com/umpty/hookhold/internal/greet"
)

func TestGreetsByName(t *testing.T) {
	t.Parallel()

	if got, want := greet.Greet("world"), "hello, world"; got != want {
		t.Errorf("Greet(%q) = %q, want %q", "world", got, want)
	}
}
