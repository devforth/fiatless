package set

import "sync"

type Set[T comparable] struct {
	mu   sync.RWMutex
	list map[T]struct{}
}

func (s *Set[T]) ensure() {
	if s.list == nil {
		s.list = make(map[T]struct{})
	}
}

func NewSet[T comparable]() *Set[T] {
	return &Set[T]{
		list: make(map[T]struct{}),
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

func (s *Set[T]) AddMulti(values ...T) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.ensure()
	for _, v := range values {
		s.list[v] = struct{}{}
	}
}

func (s *Set[T]) Remove(v T) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.list != nil {
		delete(s.list, v)
	}
}

func (s *Set[T]) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.list = make(map[T]struct{})
}

func (s *Set[T]) Size() int {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return len(s.list)
}

func (s *Set[T]) ToSlice() []T {
	s.mu.RLock()
	defer s.mu.RUnlock()

	res := make([]T, 0, len(s.list))
	for v := range s.list {
		res = append(res, v)
	}
	return res
}

type FilterFunc[T comparable] func(v T) bool

func (s *Set[T]) Filter(P FilterFunc[T]) *Set[T] {
	s.mu.RLock()
	defer s.mu.RUnlock()

	res := NewSet[T]()
	for v := range s.list {
		if P(v) {
			res.list[v] = struct{}{}
		}
	}
	return res
}

func (s *Set[T]) Union(s2 *Set[T]) *Set[T] {
	res := NewSet[T]()

	s.mu.RLock()
	for v := range s.list {
		res.list[v] = struct{}{}
	}
	s.mu.RUnlock()

	s2.mu.RLock()
	for v := range s2.list {
		res.list[v] = struct{}{}
	}
	s2.mu.RUnlock()

	return res
}

func (s *Set[T]) Intersect(s2 *Set[T]) *Set[T] {
	res := NewSet[T]()

	s.mu.RLock()
	defer s.mu.RUnlock()

	s2.mu.RLock()
	defer s2.mu.RUnlock()

	for v := range s.list {
		if _, ok := s2.list[v]; ok {
			res.list[v] = struct{}{}
		}
	}
	return res
}

func (s *Set[T]) Difference(s2 *Set[T]) *Set[T] {
	res := NewSet[T]()

	s.mu.RLock()
	defer s.mu.RUnlock()

	s2.mu.RLock()
	defer s2.mu.RUnlock()

	for v := range s.list {
		if _, ok := s2.list[v]; !ok {
			res.list[v] = struct{}{}
		}
	}
	return res
}
