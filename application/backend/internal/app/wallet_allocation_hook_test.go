package app

import (
	"context"
	"testing"
	"time"

	"fiatless/internal/app/chains"
	"fiatless/internal/config"
	"fiatless/internal/walletallocation"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// stubActivationHook is a non-nil ActivationHook used to prove collection and
// single-hook enforcement without touching a database.
type stubActivationHook struct{ id string }

func (stubActivationHook) WalletActivated(
	context.Context, *gorm.DB, walletallocation.Job, walletallocation.Allocation, time.Time,
) error {
	return nil
}

// hookChain implements chains.Chain and chains.ActivationHookProvider.
type hookChain struct {
	name      string
	networkID uuid.UUID
	hook      walletallocation.ActivationHook
}

func (c hookChain) Name() string                                    { return c.name }
func (c hookChain) Config() any                                     { return nil }
func (c hookChain) ApplyProcessMode(config.Mode) error              { return nil }
func (c hookChain) BlockchainIDs() []uuid.UUID                      { return []uuid.UUID{c.networkID} }
func (c hookChain) Init(chains.Deps) (bool, error)                  { return true, nil }
func (c hookChain) ActivationHook() walletallocation.ActivationHook { return c.hook }

// plainChain implements only chains.Chain, never contributing a hook.
type plainChain struct{ name string }

func (c plainChain) Name() string                       { return c.name }
func (c plainChain) Config() any                        { return nil }
func (c plainChain) ApplyProcessMode(config.Mode) error { return nil }
func (c plainChain) BlockchainIDs() []uuid.UUID         { return nil }
func (c plainChain) Init(chains.Deps) (bool, error) {
	return true, nil
}

func TestCollectActivationHook(t *testing.T) {
	hook := stubActivationHook{id: "canonical-evm"}
	evmID := uuid.New()

	t.Run("no provider contributes nil", func(t *testing.T) {
		got, err := collectActivationHook([]chains.Chain{plainChain{name: "tron"}})
		if err != nil || got != nil {
			t.Fatalf("collectActivationHook = %v, %v; want nil, nil", got, err)
		}
	})

	t.Run("provider returning nil is skipped", func(t *testing.T) {
		got, err := collectActivationHook([]chains.Chain{hookChain{name: "evm", networkID: evmID, hook: nil}})
		if err != nil || got != nil {
			t.Fatalf("collectActivationHook = %v, %v; want nil, nil", got, err)
		}
	})

	t.Run("single contributed hook is returned", func(t *testing.T) {
		got, err := collectActivationHook([]chains.Chain{
			plainChain{name: "tron"},
			hookChain{name: "evm", networkID: evmID, hook: hook},
		})
		if err != nil {
			t.Fatalf("collectActivationHook error = %v", err)
		}
		if got == nil {
			t.Fatal("collectActivationHook returned nil")
		}
	})

	t.Run("two disjoint contributed hooks are routed", func(t *testing.T) {
		got, err := collectActivationHook([]chains.Chain{
			hookChain{name: "evm", networkID: evmID, hook: hook},
			hookChain{name: "tron", networkID: uuid.New(), hook: stubActivationHook{id: "second"}},
		})
		if err != nil || got == nil {
			t.Fatalf("collectActivationHook = %#v, %v; want routed hook", got, err)
		}
	})

	t.Run("overlapping contributed hooks are a composition error", func(t *testing.T) {
		_, err := collectActivationHook([]chains.Chain{
			hookChain{name: "evm", networkID: evmID, hook: hook},
			hookChain{name: "evm-2", networkID: evmID, hook: stubActivationHook{id: "second"}},
		})
		if err == nil {
			t.Fatal("collectActivationHook accepted overlapping activation hooks")
		}
	})

	t.Run("hook without runtime network is refused", func(t *testing.T) {
		_, err := collectActivationHook([]chains.Chain{
			hookChain{name: "evm", hook: hook},
		})
		if err == nil {
			t.Fatal("collectActivationHook accepted a hook without a network")
		}
	})
}

var (
	_ chains.Chain                    = hookChain{}
	_ chains.ActivationHookProvider   = hookChain{}
	_ chains.Chain                    = plainChain{}
	_ walletallocation.ActivationHook = stubActivationHook{}
)
