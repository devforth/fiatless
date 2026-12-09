package app

import (
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/app/chains"
	"github.com/devforth/fiatless/application/backend/internal/config"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
)

// A chain whose composition panics, as a decoder's nil receiver did on a fresh process.
type panickingChain struct{ closed bool }

func (*panickingChain) Name() string                       { return "Panicking" }
func (*panickingChain) Config() any                        { return &struct{}{} }
func (*panickingChain) ApplyProcessMode(config.Mode) error { return nil }
func (*panickingChain) BlockchainIDs() []uuid.UUID         { return nil }
func (*panickingChain) Init(chains.Deps) (bool, error)     { panic("a decoder's nil receiver") }
func (c *panickingChain) Close() error                     { c.closed = true; return nil }

// The retry composes beside the running lanes, and nothing above it recovers: a panic must leave the chain out.
func TestAPanicWhileComposingAgainLeavesTheChainOut(t *testing.T) {
	application := &App{Config: &config.Config{Mode: config.ModeTestnet}, Repositories: &repositories.Repositories{}}
	chain := &panickingChain{}
	composed, failures := application.composeCopy(t.Context(), chain)
	if composed || len(failures) != 1 || failures[0].Chain != chain.Name() ||
		!strings.Contains(failures[0].Err.Error(), "composing panicked: a decoder's nil receiver") {
		t.Fatalf("composed %t, failures %v; want the chain left out with the panic named", composed, failures)
	}
	if !chain.closed {
		t.Fatal("the chain that panicked was not closed")
	}
}
