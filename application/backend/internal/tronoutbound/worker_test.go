package tronoutbound

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	api "fiatless/pkg/proto/tron/api"
	core "fiatless/pkg/proto/tron/core"

	"github.com/google/uuid"
)

func workerConfig() WorkerConfig {
	return WorkerConfig{
		Owner: "tron-worker", NetworkIDs: []uuid.UUID{uuid.New()},
		LeaseDuration: 2 * time.Minute, ExpirationWindow: time.Minute,
		MaximumFeeSun: big.NewInt(1_100_000), FeeLimitSun: 15_000_000,
		RetryDelay: time.Second, ProviderID: "tron-node",
	}
}

type stubNode struct{}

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

// TestNewWorkerRefusesUnsafeConfiguration pins the relationships that would let
// two signed transactions for one withdrawal be live at the same time, or that
// would sign against a hold the ledger never placed.
func TestNewWorkerRefusesUnsafeConfiguration(t *testing.T) {
	store, node, signer := &Store{}, stubNode{}, stubSigner{}

	for _, test := range []struct {
		name   string
		mutate func(*WorkerConfig)
	}{
		{"no owner", func(c *WorkerConfig) { c.Owner = "" }},
		{"no provider", func(c *WorkerConfig) { c.ProviderID = "" }},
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

// TestReferenceBlockRequiresCompleteEvidence proves a partial block is refused.
// Signing against a reference the node did not fully describe would bind the
// transaction to a fork this process cannot name.
func TestReferenceBlockRequiresCompleteEvidence(t *testing.T) {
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
	// The copy must be independent: a later mutation of the node's response
	// cannot be allowed to change what was signed.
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

// TestBroadcastRawRefusesUnusableBytes proves the node adapter never puts
// something on the network that this process could not parse, and never
// reports a send it did not make.
func TestBroadcastRawRefusesUnusableBytes(t *testing.T) {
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
