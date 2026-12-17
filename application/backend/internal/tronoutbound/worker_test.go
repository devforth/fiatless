package tronoutbound

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	api "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	core "github.com/devforth/fiatless/application/backend/internal/proto/tron/core"

	"github.com/google/uuid"
)

// The held fee is exactly the fee limit plus the bandwidth ceiling, and an activating TRX payout: the bound is inclusive.
func workerConfig() WorkerConfig {
	return WorkerConfig{
		Owner: "tron-worker", NetworkIDs: []uuid.UUID{uuid.New()},
		LeaseDuration: 2 * time.Minute, ExpirationWindow: time.Minute,
		MaximumFeeSun: big.NewInt(1_100_000), FeeLimitSun: 700_000,
		RetryDelay: time.Second, ProviderID: "tron-node", Absence: agreeingTronscan{},
	}
}

// A treasury that funds every fixture payout, for tests about something else.
type fundedTreasury struct{}

func (fundedTreasury) AccountBalanceAtHead(context.Context, string) (*big.Int, error) {
	return big.NewInt(1_000_000_000_000), nil
}

func (fundedTreasury) TRC20BalanceAtHead(context.Context, string, string) (*big.Int, error) {
	return big.NewInt(1_000_000_000_000), nil
}

func (fundedTreasury) SimulateTRC20Transfer(context.Context, string, string, []byte) (Energy, error) {
	return stubEnergy, nil
}

func (fundedTreasury) FeePricesAtHead(context.Context) (FeePrices, error) { return stubPrices, nil }

func (fundedTreasury) EnergyFactor(context.Context, string) (int64, error) { return 0, nil }

// Mainnet's chain parameters on 2026-11-15, and a transfer whose fee limit fits every fixture's.
var (
	stubPrices = FeePrices{
		BandwidthPerByte: 1_000, EnergyPerUnit: 100, AccountCreationSun: 1_000_000,
		EnergyIncreaseFactor: 2_000, EnergyMaxFactor: 34_000,
	}
	stubEnergy = Energy{Used: 1_000}
)

type stubNode struct{ fundedTreasury }

func (stubNode) NowBlock(context.Context) (*api.BlockExtention, error) {
	return &api.BlockExtention{
		Blockid:     make([]byte, 32),
		BlockHeader: &core.BlockHeader{RawData: &core.BlockHeaderRaw{Number: 7}},
	}, nil
}

func (stubNode) BroadcastRaw(context.Context, []byte) (bool, string, error) {
	return false, "", errors.New("stub node does not broadcast")
}

type stubSigner struct{}

func (stubSigner) Address() string { return "" }

func (stubSigner) Sign([]byte) ([]byte, error) {
	return nil, errors.New("stub signer does not sign")
}

func TestNewWorkerRefusesUnsafeConfiguration(t *testing.T) {
	store, node, signer := &Store{}, stubNode{}, stubSigner{}

	for _, test := range []struct {
		name   string
		mutate func(*WorkerConfig)
	}{
		{"no owner", func(c *WorkerConfig) { c.Owner = "" }},
		{"no provider", func(c *WorkerConfig) { c.ProviderID = "" }},
		{"no second source for an expired payout's absence", func(c *WorkerConfig) { c.Absence = nil }},
		{"no networks", func(c *WorkerConfig) { c.NetworkIDs = nil }},
		{"no lease", func(c *WorkerConfig) { c.LeaseDuration = 0 }},
		{"no expiration window", func(c *WorkerConfig) { c.ExpirationWindow = 0 }},
		{"expiration beyond the protocol ceiling", func(c *WorkerConfig) {
			c.LeaseDuration = 48 * time.Hour
			c.ExpirationWindow = 25 * time.Hour
		}},
		{"transaction outlives its lease", func(c *WorkerConfig) {
			c.ExpirationWindow = c.LeaseDuration
		}},
		{"no maximum fee", func(c *WorkerConfig) { c.MaximumFeeSun = nil }},
		{"zero maximum fee", func(c *WorkerConfig) { c.MaximumFeeSun = big.NewInt(0) }},
		{"negative retry delay", func(c *WorkerConfig) { c.RetryDelay = -time.Second }},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := workerConfig()
			test.mutate(&config)
			if _, err := NewWorker(store, node, signer, config); err == nil {
				t.Fatal("worker accepted an unsafe configuration")
			}
		})
	}

	if _, err := NewWorker(store, node, signer, workerConfig()); err != nil {
		t.Fatalf("a safe configuration was refused: %v", err)
	}
	// A TRC-20 call burns up to its fee limit in energy and its bandwidth on top: less held never settles.
	underHeld := workerConfig()
	underHeld.FeeLimitSun++
	if _, err := NewWorker(store, node, signer, underHeld); !errors.Is(err, ErrInvalidWorker) ||
		!strings.Contains(err.Error(), "the held fee is below what a payout can burn") ||
		strings.Contains(err.Error(), "1100001") {
		t.Fatalf("a held fee one sun below a TRC-20 call's fee limit and bandwidth: err = %v, want the named refusal", err)
	}
	// A TRX payout to a new account burns 1.1 TRX whatever the fee limit.
	trxOnly := workerConfig()
	trxOnly.FeeLimitSun = 0
	if _, err := NewWorker(store, node, signer, trxOnly); err != nil {
		t.Fatalf("a hold of exactly an activating TRX payout was refused: %v", err)
	}
	trxOnly.MaximumFeeSun = big.NewInt(1_099_999)
	if _, err := NewWorker(store, node, signer, trxOnly); !errors.Is(err, ErrInvalidWorker) ||
		!strings.Contains(err.Error(), "the held fee is below what a payout can burn") ||
		strings.Contains(err.Error(), "1099999") {
		t.Fatalf("a held fee one sun below an activating TRX payout: err = %v, want the named refusal", err)
	}
	if _, err := NewWorker(nil, node, signer, workerConfig()); !errors.Is(err, ErrInvalidWorker) {
		t.Fatalf("missing store error = %v", err)
	}
	if _, err := NewWorker(store, nil, signer, workerConfig()); !errors.Is(err, ErrInvalidWorker) {
		t.Fatalf("missing node error = %v", err)
	}
	if _, err := NewWorker(store, node, nil, workerConfig()); !errors.Is(err, ErrInvalidWorker) {
		t.Fatalf("missing signer error = %v", err)
	}
}

// No hold setting: a send holds its fee limit plus a TRC-20 call's bandwidth, and at least an activating TRX payout.
func TestTheHoldFollowsTheFeeLimit(t *testing.T) {
	t.Parallel()
	networkID := uuid.New()
	for feeLimit, want := range map[int64]int64{
		15_000_000: 15_400_000, 1_000_000: 1_400_000, 700_000: 1_100_000, 0: 1_100_000,
	} {
		config := TaskConfig{FeeLimitSun: feeLimit}.WorkerConfig(networkID)
		if config.MaximumFeeSun.Cmp(big.NewInt(want)) != 0 || config.FeeLimitSun != feeLimit {
			t.Fatalf("a fee limit of %d sun holds %s sun, want %d", feeLimit, config.MaximumFeeSun, want)
		}
		config.Absence = agreeingTronscan{}
		if _, err := NewWorker(&Store{}, stubNode{}, stubSigner{}, config); err != nil {
			t.Fatalf("the hold composed from a fee limit of %d sun is refused: %v", feeLimit, err)
		}
	}
}

func TestReferenceBlockRequiresCompleteEvidence(t *testing.T) {
	t.Parallel()
	complete := &api.BlockExtention{
		Blockid:     make([]byte, 32),
		BlockHeader: &core.BlockHeader{RawData: &core.BlockHeaderRaw{Number: 42}},
	}
	reference, err := ReferenceBlockOf(complete)
	if err != nil {
		t.Fatalf("complete reference block: %v", err)
	}
	if reference.Number != 42 || len(reference.ID) != 32 {
		t.Fatalf("reference = %#v", reference)
	}
	complete.Blockid[0] = 0xFF
	if reference.ID[0] == 0xFF {
		t.Fatal("reference block aliases the node response")
	}

	for _, test := range []struct {
		name  string
		block *api.BlockExtention
	}{
		{"nil block", nil},
		{"no header", &api.BlockExtention{Blockid: make([]byte, 32)}},
		{"no raw data", &api.BlockExtention{
			Blockid: make([]byte, 32), BlockHeader: &core.BlockHeader{},
		}},
		{"short id", &api.BlockExtention{
			Blockid:     make([]byte, 8),
			BlockHeader: &core.BlockHeader{RawData: &core.BlockHeaderRaw{Number: 1}},
		}},
		{"negative number", &api.BlockExtention{
			Blockid:     make([]byte, 32),
			BlockHeader: &core.BlockHeader{RawData: &core.BlockHeaderRaw{Number: -1}},
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := ReferenceBlockOf(test.block); err == nil {
				t.Fatal("accepted an incomplete reference block")
			}
		})
	}
}

func TestBroadcastRawRefusesUnusableBytes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	disconnected := NewNodeRPC(nil)

	for _, test := range []struct {
		name    string
		wire    []byte
		adapter *NodeRPC
		expect  string
	}{
		{"disconnected", []byte{0x01}, disconnected, "not connected"},
		{"nil adapter", []byte{0x01}, nil, "not connected"},
	} {
		t.Run(test.name, func(t *testing.T) {
			accepted, _, err := test.adapter.BroadcastRaw(ctx, test.wire)
			if err == nil || !strings.Contains(err.Error(), test.expect) {
				t.Fatalf("error = %v, want %q", err, test.expect)
			}
			if accepted {
				t.Fatal("a refused broadcast reported acceptance")
			}
		})
	}
}
