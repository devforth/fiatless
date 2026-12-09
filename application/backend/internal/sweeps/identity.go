package sweeps

import (
	"context"
	"sync"

	"github.com/devforth/fiatless/application/backend/internal/tasks"

	"github.com/google/uuid"
)

type identifiedKey struct{}

// Reservation asks each network's identity once a burst: the burst ends at any failed run, and the next asks again.
// Signing paths never carry it, so every leg that signs asks.
func IdentifyOncePerBurst(ctx context.Context) context.Context {
	return context.WithValue(ctx, identifiedKey{}, tasks.BurstMemo(ctx))
}

// Runs check unless this burst's reservation already saw the network's node answer as itself.
func OnceABurst(ctx context.Context, network uuid.UUID, check func() error) error {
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
	return OnceABurst(ctx, network, func() error {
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
