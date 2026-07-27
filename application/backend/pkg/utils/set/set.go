// Package set is a minimal concurrent set. It carries only the operations the
// codebase actually performs — construct, add, membership — because the rest
// of a generic set API is trivial to add back the day a caller needs it, and
// unused generic methods are surface with no reader to keep them honest.
package set

import "sync"

type Set[T comparable] struct {
	mu   sync.RWMutex
	list map[T]struct{}
}

func NewSet[T comparable]() *Set[T] {
	return &Set[T]{list: make(map[T]struct{})}
}

// ensure keeps the zero value usable: a Set declared but never constructed
// still accepts Add.
func (s *Set[T]) ensure() {
	if s.list == nil {
		s.list = make(map[T]struct{})
	}
}

func (s *Set[T]) Has(v T) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.list == nil {
		return false
	}
	_, ok := s.list[v]
	return ok
}

func (s *Set[T]) Add(v T) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.ensure()
	s.list[v] = struct{}{}
}
