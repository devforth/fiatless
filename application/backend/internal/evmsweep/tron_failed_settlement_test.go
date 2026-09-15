package evmsweep

import (
	"context"
	"crypto/ecdsa"
	"math/big"
	"testing"
	"time"

	"fiatless/internal/models"
	"fiatless/internal/tronoutbound"
	tronaddress "fiatless/pkg/blockchains/tron/address"
	"fiatless/pkg/chainhash"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
)

// This file drives a real Tron sweep, end to end and against Postgres, to the
// point where the chain has answered — and then answers BOTH ways.
//
// Every other Tron sweep test in this package either checks a pure function or
// proves a raw query parses. None of them could see P0.5, because P0.5 is not a
// query that fails: it is a query that succeeds and then ignores what it read.

const (
	tronSweepFixtureProject   = "00000000-0000-0000-0000-000000000001"
	tronSweepFixtureReference = "0x2b6653dc"
	tronSweepFixtureOwner     = "tron-sweep-settlement-test"
)

type tronSweepKey struct {
	key     *ecdsa.PrivateKey
	address string
}

func (k *tronSweepKey) Address() string { return k.address }

func (k *tronSweepKey) Sign(digest []byte) ([]byte, error) {
	return crypto.Sign(digest, k.key)
}

func newTronSweepKey(t *testing.T) *tronSweepKey {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := tronaddress.NewTronAddressFromPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return &tronSweepKey{key: key, address: parsed.String()}
}

// tronSweepFixtureResolver hands back the deposit wallet's own key. Production
// derives it from the mnemonic; here it is generated, and the fixture writes the
// SAME address into deposit_wallets, so a resolver that returned the wrong key
// would be caught by the signing boundary rather than quietly signing.
type tronSweepFixtureResolver struct{ key *tronSweepKey }

func (r tronSweepFixtureResolver) ResolveTronSourceSigner(
	_ context.Context, identity SourceSignerIdentity,
) (ResolvedTronSourceSigner, error) {
	if identity.SourceAddress != r.key.address {
		return ResolvedTronSourceSigner{}, ErrSourceSignerMismatch
	}
	signer, err := tronoutbound.NewKeySigner(r.key.key)
	if err != nil {
		return ResolvedTronSourceSigner{}, err
	}
	return NewResolvedTronSourceSigner(
		signer, "local://fiatless-test/tron/sweep", "version-1",
	)
}

func tronSweepPolicies(t *testing.T) PolicySet {
	t.Helper()
	set, err := NewPolicySet([]AssetPolicy{{
		Namespace: TronProfile.Namespace, Reference: tronSweepFixtureReference,
		AssetKey: "native", MinimumSweepAmount: "0.000001", RetainAmount: "0",
	}})
	if err != nil {
		t.Fatalf("build the Tron sweep policy set: %v", err)
	}
	return set
}

// sweepToReservation runs the lane up to and including the fee hold, which is
// the state in which a preparation is claimable. It stops short of signing.
func (f *tronSweepFixture) sweepToReservation(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	if err := f.worker.QueueSessions(ctx); err != nil {
		t.Fatalf("queue the Tron sweep session: %v", err)
	}
	lease, err := f.store.ClaimPlanningForNetworks(
		ctx, "tron-planner", time.Minute, []uuid.UUID{f.blockchainID},
	)
	if err != nil || lease == nil {
		t.Fatalf("claim planning: lease=%v err=%v", lease, err)
	}
	if _, err := f.store.AdvancePlanningPage(ctx, *lease, 50); err != nil {
		t.Fatalf("advance planning: %v", err)
	}
	f.sessionID = lease.SessionID
	if err := f.worker.ReserveNext(ctx); err != nil {
		t.Fatalf("reserve the Tron sweep: %v", err)
	}
	if got := f.scalar(t, `
		SELECT count(*) FROM evm_sweep_fee_reservations
		 WHERE blockchain_id = ? AND status = 'active'
	`, f.blockchainID); got != 1 {
		t.Fatalf("reservation did not hold a fee: %d active holds", got)
	}
}

// sweepToBroadcast runs the real lane: open the session, enrol the wallet,
// observe and plan and hold the fee, then sign and send. It returns the exact
// signed hash, which is the only handle settlement joins on.
func (f *tronSweepFixture) sweepToBroadcast(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	f.sweepToReservation(t)
	if err := f.worker.ProcessNext(ctx); err != nil {
		t.Fatalf("broadcast the Tron sweep: %v", err)
	}
	hash := f.text(t, `
		SELECT intent.tx_hash
		  FROM evm_sweep_signed_transaction_intents AS intent
		  JOIN evm_sweep_leg_executions AS execution
		    ON execution.id = intent.evm_sweep_leg_execution_id
		 WHERE execution.blockchain_id = ? AND execution.status = 'broadcast'
	`, f.blockchainID)
	// Asked of pkg/chainhash rather than of a length and a prefix: version 18
	// gave Tron its native bare-hex spelling, and a fixture that restates the
	// rule by hand is a fixture that can disagree with the writer -- which is
	// exactly what it did, asserting "0x" + 64 while the lane had moved on.
	if !chainhash.ValidTransaction(chainhash.Tron, hash) {
		t.Fatalf("broadcast Tron sweep intent is not in Tron's spelling: %q", hash)
	}
	return hash
}

// tronSweepFixture is the shared consolidation core plus the Tron worker and
// its keys. The fee is burned from the swept account and the fee effect names
// the deposit wallet, which is how the Tron decoder records it.
type tronSweepFixture struct {
	*consolidationCore
	worker   *TronSweepWorker
	deposit  *tronSweepKey
	treasury *tronSweepKey
}

func newTronSweepFixture(t *testing.T) *tronSweepFixture {
	t.Helper()
	treasury, deposit := newTronSweepKey(t), newTronSweepKey(t)
	core := seedConsolidationChain(t, consolidationSeed{
		coinCode: "trx", coinName: "Tronix", symbol: "TRX", chainCode: "tron", chainName: "Tron",
		network: string(models.TronTestnetNile), namespace: TronProfile.Namespace,
		reference: tronSweepFixtureReference, checkpointStream: TronProfile.CheckpointStream,
		nativeDecimals: 6, signerProfile: "tron-sweep", coinType: 195, addressType: "tron_base58check",
		treasuryAddress: treasury.Address(), depositAddress: deposit.Address(),
		owner: tronSweepFixtureOwner, seedCredit: "100",
		feeEventKind: "tron_transaction_fee", keyPrefix: "tron", txHashWidth: 8,
		feeEffectNamesWallet: true,
	})
	core.requestAsset(t, core.nativeAsset)
	fixture := &tronSweepFixture{consolidationCore: core, deposit: deposit, treasury: treasury}
	fixture.creditDeposit(t, core.nativeAsset, "10")
	db, blockchainID := core.db, core.blockchainID
	policies := tronSweepPolicies(t)
	store, err := NewStore(db, policies)
	if err != nil {
		t.Fatal(err)
	}
	executions, err := NewTronExecutionStore(
		db, policies, tronSweepFixtureResolver{key: deposit},
	)
	if err != nil {
		t.Fatal(err)
	}
	node := stubTronNode{
		reference:      tronSweepFixtureReference,
		balance:        big.NewInt(20_000_000),
		prices:         TronFeePrices{BandwidthPerByte: 1000, EnergyPerUnit: 420},
		referenceBlock: tronoutbound.ReferenceBlock{Number: 1, ID: make([]byte, 32)},
	}
	observation, err := NewTronObservationNetwork(
		blockchainID, tronSweepFixtureReference, "tron-sweep-grpc", node,
	)
	if err != nil {
		t.Fatal(err)
	}
	planning, err := NewTronPlanningNetwork(
		blockchainID, tronSweepFixtureReference, "tron-sweep-grpc", node,
		TronFeePolicyDigest(),
	)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := NewTronSweepWorker(
		store, executions, observation, planning,
		&stubTronBroadcaster{accepted: true, code: "SUCCESS"},
		TronSweepWorkerConfig{
			Owner: tronSweepFixtureOwner, LeaseDuration: 2 * time.Minute,
			PlanningPageSize: 50, NodeTimeout: 20 * time.Second,
			BroadcastTimeout: 15 * time.Second,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	fixture.store, fixture.executions, fixture.worker = store, executions, worker
	return fixture
}

// ── consolidationLane ────────────────────────────────────────────────────

func (f *tronSweepFixture) core() *consolidationCore { return f.consolidationCore }

func (f *tronSweepFixture) settle(t *testing.T) *SweepSettlementResult {
	t.Helper()
	result, err := f.executions.SettleNextCanonicalSweep(
		context.Background(), tronSweepFixtureOwner, []uuid.UUID{f.blockchainID},
	)
	if err != nil {
		t.Fatalf("settle the Tron sweep: %v", err)
	}
	return &result
}

func (f *tronSweepFixture) secondDeposit(t *testing.T) {
	t.Helper()
	f.creditDeposit(t, f.nativeAsset, "7")
}

func (f *tronSweepFixture) queueSessions(ctx context.Context) error {
	return f.worker.QueueSessions(ctx)
}

// secondRound: the same address is enrolled again, which the per-asset lane
// index only allows because the first item left 'reserved'.
func (f *tronSweepFixture) secondRound(t *testing.T, _ uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	lease, err := f.store.ClaimPlanningForNetworks(
		ctx, "tron-planner-2", time.Minute, []uuid.UUID{f.blockchainID},
	)
	if err != nil || lease == nil {
		t.Fatalf("claim the second planning round: lease=%v err=%v", lease, err)
	}
	if _, err := f.store.AdvancePlanningPage(ctx, *lease, 50); err != nil {
		t.Fatalf("advance the second planning round: %v", err)
	}
	if got := f.scalar(t, `
		SELECT count(*) FROM evm_sweep_items
		 WHERE blockchain_id = ? AND session_id = ? AND status = 'queued'
		   AND source_address = ?
	`, f.blockchainID, lease.SessionID, f.deposit.Address()); got != 1 {
		t.Fatal("the swept address was not enrolled by the second round")
	}
}
