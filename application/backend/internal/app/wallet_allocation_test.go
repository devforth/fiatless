package app

import (
	"context"
	"testing"

	"fiatless/internal/app/chains"
	"fiatless/internal/config"
	"fiatless/internal/walletallocation"

	"github.com/google/uuid"
)

type walletCapabilityChain struct {
	networkID uuid.UUID
}

func (c walletCapabilityChain) Name() string                       { return "wallet-capability-test" }
func (c walletCapabilityChain) Config() any                        { return nil }
func (c walletCapabilityChain) ApplyProcessMode(config.Mode) error { return nil }
func (c walletCapabilityChain) BlockchainIDs() []uuid.UUID         { return []uuid.UUID{c.networkID} }
func (c walletCapabilityChain) Init(chains.Deps) (bool, error) {
	return true, nil
}
func (c walletCapabilityChain) DepositWalletAllocators() ([]*walletallocation.ManagerAllocator, error) {
	allocator, err := walletallocation.NewManagerAllocator(
		c.networkID,
		"test_address",
		func(context.Context, uuid.UUID) (string, error) { return "unused", nil },
	)
	if err != nil {
		return nil, err
	}
	return []*walletallocation.ManagerAllocator{allocator}, nil
}

func TestDisabledLocalWalletWorkerStillPublishesAPIOnlyCapabilities(t *testing.T) {
	t.Setenv("DEPOSIT_WALLET_WORKER_ENABLED", "false")
	networkID := uuid.New()
	task, capabilities, err := buildDepositWalletAllocationTask(
		context.Background(), nil, []chains.Chain{walletCapabilityChain{networkID: networkID}},
	)
	if err != nil {
		t.Fatalf("build disabled wallet task: %v", err)
	}
	if task != nil {
		t.Fatal("disabled process unexpectedly created a local wallet task")
	}
	if len(capabilities) != 1 || capabilities[networkID] != "test_address" {
		t.Fatalf("API-only capabilities = %#v", capabilities)
	}
}

var _ chains.Chain = walletCapabilityChain{}
var _ chains.DepositWalletAllocatorProvider = walletCapabilityChain{}
