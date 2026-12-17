package sweeps

import (
	"context"
	"sync"

	"github.com/google/uuid"
)

type identifiedKey struct{}

// Runs check unless this planner pass already saw the network's node answer as itself; a signing path carries no pass,
// so every leg that signs asks.
func oncePerPass(ctx context.Context, network uuid.UUID, check func() error) error {
	seen, _ := ctx.Value(identifiedKey{}).(*sync.Map)
	if seen != nil {
		if _, ok := seen.Load(network); ok {
			return nil
		}
	}
	if err := check(); err != nil {
		return err
	}
	if seen != nil {
		seen.Store(network, true)
	}
	return nil
}

// The node's answer to which network it serves, against the one the lane binds; mismatch is the family's refusal.
type ReferenceNode interface {
	NetworkReference(context.Context) (string, error)
}

func identifyReference(ctx context.Context, network uuid.UUID, reference string, node ReferenceNode, wrong error) error {
	return oncePerPass(ctx, network, func() error {
		observed, err := node.NetworkReference(ctx)
		if err != nil {
			return err
		}
		if observed != reference {
			return wrong
		}
		return nil
	})
}
