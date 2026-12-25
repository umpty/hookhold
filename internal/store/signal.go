package store

import "sync"

// Signal wakes everybody who waits for the next change.
type Signal struct {
	mutex sync.Mutex
	next  chan struct{}
}

func newSignal() *Signal {
	return &Signal{next: make(chan struct{})}
}

// Next returns a channel that is closed at the next change. Get it before looking at the state, so that nothing is missed.
func (s *Signal) Next() <-chan struct{} {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	return s.next
}

// Raise wakes everybody who waits.
func (s *Signal) Raise() {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	close(s.next)
	s.next = make(chan struct{})
}
