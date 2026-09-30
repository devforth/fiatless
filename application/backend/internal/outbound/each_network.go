package outbound

import (
	"errors"

	"github.com/google/uuid"
)

// Runs every item; one that fails stops only the rest of its own network this tick, and the tick reports it.
func EachNetwork[T any](items []T, network func(T) uuid.UUID, run func(T) error) error {
	var failed []error
	stopped := make(map[uuid.UUID]bool)
	for _, item := range items {
		id := network(item)
		if stopped[id] {
			continue
		}
		if err := run(item); err != nil {
			stopped[id] = true
			failed = append(failed, err)
		}
	}
	return errors.Join(failed...)
}
