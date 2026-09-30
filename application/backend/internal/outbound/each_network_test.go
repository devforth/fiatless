package outbound

import (
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"
)

type networkItem struct {
	network uuid.UUID
	name    string
}

// A node that fails one item is not asked about the rest of its network this tick; every other network still runs.
func TestAFailureStopsOnlyItsOwnNetworksItems(t *testing.T) {
	down, up := uuid.New(), uuid.New()
	unreachable := errors.New("dial tcp: connection refused")
	for _, order := range [][]networkItem{
		{{down, "down-1"}, {down, "down-2"}, {up, "up-1"}, {up, "up-2"}},
		{{up, "up-1"}, {down, "down-1"}, {up, "up-2"}, {down, "down-2"}},
	} {
		var ran []string
		err := EachNetwork(order, func(item networkItem) uuid.UUID { return item.network },
			func(item networkItem) error {
				ran = append(ran, item.name)
				if item.network == down {
					return unreachable
				}
				return nil
			})
		if !errors.Is(err, unreachable) {
			t.Fatalf("the tick = %v, want it failed with the unreachable node's error", err)
		}
		slices.Sort(ran)
		if want := []string{"down-1", "up-1", "up-2"}; !slices.Equal(ran, want) {
			t.Fatalf("ran %v, want %v: the down network's first item, and every item of the other", ran, want)
		}
	}
	if err := EachNetwork([]networkItem{{up, "up-1"}}, func(item networkItem) uuid.UUID { return item.network },
		func(networkItem) error { return nil }); err != nil {
		t.Fatalf("a tick with nothing failing = %v", err)
	}
}
