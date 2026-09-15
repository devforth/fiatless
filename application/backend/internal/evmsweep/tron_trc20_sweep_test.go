package evmsweep

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
	"fiatless/internal/tronoutbound"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
)

// This file drives a real two-leg TRC-20 sweep, end to end and against
// Postgres: the treasury tops up a deposit wallet that holds tokens but no TRX,
// the top-up confirms and settles, and the deposit wallet then pays the token
// transfer with the TRX it was given. Until 2026-09-14 no test in the suite
// ran the Tron lane past a single native leg, which is how the token leg could
// be signed against evidence taken before the top-up and refused at broadcast
// on the first real TRC-20 sweep on Nile.

const trc20SweepFixtureContract = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"

// The stub chain's prices are 1000 SUN per byte, 420 SUN per energy unit, one
// energy unit per transfer and no activation fee, so:
//
//	token leg ceiling  = 400 bytes * 1000 + 1 * 420 = 400,420 SUN
//	gas top-up ceiling = 320 bytes * 1000           = 320,000 SUN
//
// The deposit wallet starts with no TRX, so the top-up delivers the whole token
// ceiling and the one hold is the sum of both ceilings.
const (
	trc20FixtureTokenCeilingSun = 400_420
	trc20FixtureTopUpCeilingSun = 320_000
)

// tronLedgerNode answers per address, so the deposit wallet can start empty of
// TRX and be topped up between the two legs. The worker's networks hold the
// pointer, and the test moves the balances after they are built.
type tronLedgerNode struct {
	reference      string
	trx            map[string]*big.Int
	token          map[string]*big.Int
	prices         TronFeePrices
	referenceBlock tronoutbound.ReferenceBlock
}

func (n *tronLedgerNode) NetworkReference(context.Context) (string, error) {
	return n.reference, nil
}

func (n *tronLedgerNode) AccountBalanceAtHead(_ context.Context, address string) (*big.Int, error) {
	if balance, ok := n.trx[address]; ok {
		return new(big.Int).Set(balance), nil
	}
	return big.NewInt(0), nil
}

func (n *tronLedgerNode) TRC20BalanceAtHead(_ context.Context, _ string, holder string) (*big.Int, error) {
	if balance, ok := n.token[holder]; ok {
		return new(big.Int).Set(balance), nil
	}
	return big.NewInt(0), nil
}

func (n *tronLedgerNode) EstimateEnergyAtHead(context.Context, string, string, []byte) (int64, error) {
	return 1, nil
}

func (n *tronLedgerNode) FeePricesAtHead(context.Context) (TronFeePrices, error) {
	return n.prices, nil
}

func (n *tronLedgerNode) ReferenceBlockAtHead(context.Context) (tronoutbound.ReferenceBlock, error) {
	return n.referenceBlock, nil
}

// tronSweepKeyring resolves by address the two keys a two-leg sweep needs: the
// treasury signs the top-up, the deposit wallet signs the token transfer.
type tronSweepKeyring map[string]*tronSweepKey

func (r tronSweepKeyring) ResolveTronSourceSigner(
	_ context.Context, identity SourceSignerIdentity,
) (ResolvedTronSourceSigner, error) {
	key, ok := r[identity.SourceAddress]
	if !ok {
		return ResolvedTronSourceSigner{}, ErrSourceSignerMismatch
	}
	signer, err := tronoutbound.NewKeySigner(key.key)
	if err != nil {
		return ResolvedTronSourceSigner{}, err
	}
	return NewResolvedTronSourceSigner(
		signer, "local://fiatless-test/tron/sweep", "version-1",
	)
}

type tronTRC20SweepFixture struct {
	*consolidationCore
	worker       *TronSweepWorker
	broadcaster  *stubTronBroadcaster
	node         *tronLedgerNode
	deposit      *tronSweepKey
	treasury     *tronSweepKey
	tokenAsset   uuid.UUID
	treasuryRow  uuid.UUID
	headPosition int64
}

func newTronTRC20SweepFixture(t *testing.T) *tronTRC20SweepFixture {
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
	db, blockchainID := core.db, core.blockchainID
	tokenKey := TronProfile.tokenAssetKey(trc20SweepFixtureContract)
	tokenAsset := provisioning.DeriveCanonicalAssetID(blockchainID, tokenKey)
	testutil.MustExec(t, db, `
		INSERT INTO chain_assets (
			id, blockchain_id, coin_id, asset_key, standard, amount_model, decimals,
			identity, registered_revision, created_at, updated_at
		) VALUES (?, ?, ?, ?, 'tron_trc20', 'atomic_integer', 6,
			jsonb_build_object('contract_address', ?::text), 1, now(), now())`,
		tokenAsset, blockchainID, core.coinID, tokenKey, trc20SweepFixtureContract)
	testutil.MustExec(t, db, `
		INSERT INTO chain_asset_states (
			chain_asset_id, blockchain_id, state, deposit_enabled, withdraw_enabled,
			sweep_enabled, allowlist_revision, verified_position, verified_block_hash,
			created_at, updated_at
		) VALUES (?, ?, 'active', true, true, true, 1, 1, ?, now(), now())`,
		tokenAsset, blockchainID, core.seed.blockHash(t, "ab"))
	core.requestAsset(t, tokenAsset)
	core.creditDeposit(t, tokenAsset, "100")

	policies, err := NewPolicySet([]AssetPolicy{
		{Namespace: TronProfile.Namespace, Reference: tronSweepFixtureReference,
			AssetKey: "native", MinimumSweepAmount: "0.000001", RetainAmount: "0"},
		{Namespace: TronProfile.Namespace, Reference: tronSweepFixtureReference,
			AssetKey: tokenKey, MinimumSweepAmount: "1", RetainAmount: "0"},
	})
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewStore(db, policies)
	if err != nil {
		t.Fatal(err)
	}
	executions, err := NewTronExecutionStore(db, policies, tronSweepKeyring{
		treasury.Address(): treasury, deposit.Address(): deposit,
	})
	if err != nil {
		t.Fatal(err)
	}
	node := &tronLedgerNode{
		reference: tronSweepFixtureReference,
		// The treasury is funded; the deposit wallet holds the tokens and no TRX.
		trx:            map[string]*big.Int{treasury.Address(): big.NewInt(50_000_000)},
		token:          map[string]*big.Int{deposit.Address(): big.NewInt(100_000_000)},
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
	broadcaster := &stubTronBroadcaster{accepted: true, code: "SUCCESS"}
	worker, err := NewTronSweepWorker(
		store, executions, observation, planning, broadcaster,
		TronSweepWorkerConfig{
			Owner: tronSweepFixtureOwner, LeaseDuration: 2 * time.Minute,
			PlanningPageSize: 50, NodeTimeout: 20 * time.Second,
			BroadcastTimeout: 15 * time.Second,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	core.store, core.executions = store, executions
	return &tronTRC20SweepFixture{
		consolidationCore: core, worker: worker, broadcaster: broadcaster, node: node,
		deposit: deposit, treasury: treasury, tokenAsset: tokenAsset,
		treasuryRow: uuid.MustParse(core.text(t, `
			SELECT id::text FROM wallets WHERE meta_id = ? AND "index" = 0`, core.metaID)),
		headPosition: 1,
	}
}

// reserve runs the lane up to and including the fee hold: the session, the
// planning page, the observation of both balances and the two-leg plan.
func (f *tronTRC20SweepFixture) reserve(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	if err := f.worker.QueueSessions(ctx); err != nil {
		t.Fatalf("queue the Tron sweep session: %v", err)
	}
	// The cluster opens two sessions, native TRX and the token; plan both so
	// the token item is enrolled whichever the planner claims first.
	for planned := 0; planned < 2; planned++ {
		lease, err := f.store.ClaimPlanningForNetworks(
			ctx, "tron-planner", time.Minute, []uuid.UUID{f.blockchainID},
		)
		if err != nil || lease == nil {
			t.Fatalf("claim planning round %d: lease=%v err=%v", planned, lease, err)
		}
		if _, err := f.store.AdvancePlanningPage(ctx, *lease, 50); err != nil {
			t.Fatalf("advance planning round %d: %v", planned, err)
		}
		if lease.ChainAssetID == f.tokenAsset {
			f.sessionID = lease.SessionID
		}
	}
	if err := f.worker.ReserveNext(ctx); err != nil {
		t.Fatalf("reserve the TRC-20 sweep: %v", err)
	}
	if got := f.scalar(t, `
		SELECT count(*) FROM evm_sweep_erc20_plan_legs WHERE blockchain_id = ?
	`, f.blockchainID); got != 2 {
		t.Fatalf("the plan has %d legs, want a gas top-up and a token transfer", got)
	}
	want := decimal.NewFromInt(trc20FixtureTokenCeilingSun + trc20FixtureTopUpCeilingSun).
		Shift(-6).String()
	if got := f.text(t, `
		SELECT amount::text FROM evm_sweep_fee_reservations
		 WHERE blockchain_id = ? AND status = 'active'
	`, f.blockchainID); decimal.RequireFromString(got).String() != want {
		t.Fatalf("the hold is %s TRX, want both ceilings %s", got, want)
	}
}

// broadcastNext signs and sends the next claimable leg and returns its hash.
func (f *tronTRC20SweepFixture) broadcastNext(t *testing.T, kind string) string {
	t.Helper()
	if err := f.worker.ProcessNext(context.Background()); err != nil {
		t.Fatalf("broadcast the %s leg: %v", kind, err)
	}
	return f.text(t, `
		SELECT intent.tx_hash
		  FROM evm_sweep_signed_transaction_intents AS intent
		  JOIN evm_sweep_leg_executions AS execution
		    ON execution.id = intent.evm_sweep_leg_execution_id
		 WHERE execution.blockchain_id = ? AND execution.kind = ?
		   AND execution.status = 'broadcast'
	`, f.blockchainID, kind)
}

// advanceHead writes the next canonical block and moves the checkpoint onto
// it, the way the scanner does between a broadcast and its confirmation. The
// reference block the lane observes against follows the checkpoint, so a
// second observation of the same item lands on a new row rather than replaying
// the plan's.
func (f *tronTRC20SweepFixture) advanceHead(t *testing.T) {
	t.Helper()
	parent := f.text(t, `SELECT block_hash FROM chain_blocks WHERE id = ?`, f.blockID)
	f.headPosition++
	blockID := uuid.New()
	hash := f.seed.blockHash(t, fmt.Sprintf("%02x", 0x10+f.headPosition))
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, now(), 'canonical', 'finalized', now(), now())`,
		blockID, f.blockchainID, f.headPosition, hash, parent)
	testutil.MustExec(t, f.db, `
		UPDATE chain_sync_checkpoints
		   SET version = version + 1, next_position = ?, last_block_id = ?,
		       last_block_hash = ?, observed_position = ?, observed_hash = ?,
		       last_successful_scan_at = now(), node_heads_observed_at = now(),
		       updated_at = now()
		 WHERE blockchain_id = ? AND stream = ?`,
		f.headPosition+1, blockID, hash, f.headPosition, hash,
		f.blockchainID, TronProfile.CheckpointStream)
	f.blockID = blockID
}

// confirm writes what canonical ingestion would once a broadcast leg lands in
// the head block: the confirmed transaction from payer, and the fee it burned
// as an event, an effect on the payer's wallet and a debit on the project's
// native account.
func (f *tronTRC20SweepFixture) confirm(
	t *testing.T, txHash, payer string, payerWallet uuid.UUID, feeSun int64,
) {
	t.Helper()
	var block struct {
		Position int64  `gorm:"column:position"`
		Hash     string `gorm:"column:block_hash"`
	}
	if err := f.db.Raw(`SELECT position, block_hash FROM chain_blocks WHERE id = ?`, f.blockID).
		Scan(&block).Error; err != nil || block.Hash == "" {
		t.Fatalf("read the head block: hash=%q err=%v", block.Hash, err)
	}
	var required, version int
	if err := f.db.Raw(`
		SELECT policy.required_confirmation_count, policy.version
		  FROM confirmation_policy_heads AS head
		  JOIN confirmation_policies AS policy ON policy.id = head.policy_id
		 WHERE head.blockchain_id = ?
	`, f.blockchainID).Row().Scan(&required, &version); err != nil {
		t.Fatalf("load the confirmation policy: %v", err)
	}
	txID, eventID, effectID := uuid.New(), uuid.New(), uuid.New()
	feeDisplay := decimal.NewFromInt(feeSun).Shift(-6).String()
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, succeeded, sender_address, fee, raw_fee,
			effective_policy_id, effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, 'confirmed', true, ?, ?::numeric, ?, ?, ?,
			'count', ?, ?, 0, 100, now(), now(), false, now(), now())`,
		txID, f.blockchainID, txHash, f.blockID, block.Position, block.Hash,
		payer, feeDisplay, feeDisplay, f.policyID, version, required, required)
	if feeSun == 0 {
		return
	}
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash,
			chain_transaction_id, event_key, tx_id, event_kind, source, status,
			finality, allowlist_revision, event_time, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'tron_transaction_fee', 'node',
			'canonical', 'finalized', 1, now(), now(), now())`,
		eventID, f.blockchainID, f.blockID, block.Position, block.Hash, txID,
		"tron:"+txHash+":fee", txHash)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			wallet_id, address, amount, raw_amount, kind, created_at
		) VALUES (?, ?, ?, ?, 0, ?, ?, ?, (-?::numeric), ?, 'fee', now())`,
		effectID, f.blockchainID, eventID, "payer:"+payer, f.nativeAsset, payerWallet, payer,
		feeDisplay, "-"+feeDisplay)
	testutil.MustExec(t, f.db, `
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, project_id, blockchain_id, chain_asset_id,
			direction, amount, raw_amount, role, source_type, chain_effect_id,
			created_by, effective_at, created_at
		) VALUES (?, ?, ?, ?, ?, 'debit', ?::numeric, ?, 'network_fee',
			'chain_effect', ?, ?, now(), now())`,
		uuid.New(), f.accountID, f.projectID, f.blockchainID, f.nativeAsset,
		feeDisplay, feeDisplay, effectID, f.seed.owner)
}

// topUpLands is what the chain shows once the gas top-up confirmed: the
// deposit wallet now holds the TRX the token leg will burn, both in the
// confirmed ledger and at the node's head.
func (f *tronTRC20SweepFixture) topUpLands(t *testing.T, gasHash string) {
	t.Helper()
	f.advanceHead(t)
	f.confirm(t, gasHash, f.treasury.Address(), f.treasuryRow, 100_000)
	f.creditDeposit(t, f.nativeAsset,
		decimal.NewFromInt(trc20FixtureTokenCeilingSun).Shift(-6).String())
	f.node.trx[f.deposit.Address()] = big.NewInt(trc20FixtureTokenCeilingSun)
}

func (f *tronTRC20SweepFixture) settle(t *testing.T) SweepSettlementResult {
	t.Helper()
	result, err := f.executions.SettleNextCanonicalSweep(
		context.Background(), tronSweepFixtureOwner, []uuid.UUID{f.blockchainID},
	)
	if err != nil {
		t.Fatalf("settle the Tron sweep: %v", err)
	}
	return result
}

// TestATRC20SweepToppedUpByTheTreasuryTransfersTheToken is the positive
// property of the two-leg lane: after the top-up settles, the token leg is
// signed against a balance observed AFTER the top-up, sent, and settled with
// the plan's one hold consumed.
//
// The plan's own observation predates the top-up by construction, and
// validateDependentTokenLegEvidence refuses to prove a token leg against it;
// the EVM worker re-observes before signing for exactly this reason. A Tron
// lane that skipped that step signed the token leg anyway, and the broadcast
// re-proof refused what signing had accepted: on the first real TRC-20 sweep
// on Nile the top-up was delivered into the deposit wallet and the token leg
// parked in reconciliation with nothing sent.
func TestATRC20SweepToppedUpByTheTreasuryTransfersTheToken(t *testing.T) {
	f := newTronTRC20SweepFixture(t)
	f.reserve(t)

	gasHash := f.broadcastNext(t, "gas_top_up")
	f.topUpLands(t, gasHash)
	if result := f.settle(t); !result.Settled || result.ItemSettled || result.Failed {
		t.Fatalf("the gas top-up settled as %+v, want settled with the item still open", result)
	}

	tokenHash := f.broadcastNext(t, "token_transfer")
	if got := f.scalar(t, `
		SELECT count(*) FROM evm_sweep_erc20_balance_observations
		 WHERE blockchain_id = ? AND node_native_balance_atomic >= ?
	`, f.blockchainID, trc20FixtureTokenCeilingSun); got != 1 {
		t.Fatalf("%d observations show the topped-up TRX; the token leg must be signed against one", got)
	}
	if f.broadcaster.calls != 2 {
		t.Fatalf("%d transactions were sent, want the top-up and the token transfer", f.broadcaster.calls)
	}

	f.advanceHead(t)
	f.confirm(t, tokenHash, f.deposit.Address(), f.depositRowID, trc20FixtureTokenCeilingSun)
	if result := f.settle(t); !result.Settled || !result.ItemSettled || result.Failed {
		t.Fatalf("the token transfer settled as %+v, want the item settled", result)
	}
	if got := f.scalar(t, `
		SELECT count(*) FROM evm_sweep_leg_executions
		 WHERE blockchain_id = ? AND status = 'settled'`, f.blockchainID); got != 2 {
		t.Fatalf("%d legs settled, want both", got)
	}
	if got := f.scalar(t, `
		SELECT count(*) FROM evm_sweep_fee_reservations
		 WHERE blockchain_id = ? AND status = 'active'`, f.blockchainID); got != 0 {
		t.Fatalf("%d fee holds are still active after the plan settled", got)
	}
}

// TestATronTokenLegIsNotSignedWithoutAFreshObservation is the signing
// boundary's half: a dependent token leg whose only evidence predates the
// top-up must be refused BEFORE a key is used, not after, by the same
// freshness proof the broadcast path applies. Signing first and refusing at
// broadcast leaves signed bytes and a reconciliation case behind for a
// transaction that was never sendable.
func TestATronTokenLegIsNotSignedWithoutAFreshObservation(t *testing.T) {
	f := newTronTRC20SweepFixture(t)
	f.reserve(t)
	gasHash := f.broadcastNext(t, "gas_top_up")
	f.topUpLands(t, gasHash)
	f.settle(t)

	ctx := context.Background()
	lease, err := f.executions.ClaimPreparation(
		ctx, tronSweepFixtureOwner, 2*time.Minute, []uuid.UUID{f.blockchainID},
	)
	if err != nil || lease == nil || lease.Kind != "token_transfer" {
		t.Fatalf("claim the token leg: lease=%+v err=%v", lease, err)
	}
	// No observation has been taken since the plan's.
	_, err = f.executions.PrepareTronSignedAttempt(ctx, *lease, f.worker.planning)
	if !errors.Is(err, ErrExecutionConflict) {
		t.Fatalf("PrepareTronSignedAttempt() with only the plan's observation = %v, want ErrExecutionConflict", err)
	}
	if got := f.scalar(t, `
		SELECT count(*) FROM evm_sweep_signed_transaction_intents
		 WHERE evm_sweep_leg_execution_id = ?`, lease.ExecutionID); got != 0 {
		t.Fatal("a token leg was signed against evidence older than its top-up")
	}
}

// TestAPreSendRefusalNamesItsCause: the broadcast path re-proves the plan's
// evidence before sending, and a refusal there is a durable rejection with
// nothing sent. That rejection used to surface as the bare sentinel, which
// hid WHICH proof refused it; the token leg on Nile parked in reconciliation
// behind "rejected before send" and the cause had to be recovered by reading
// every pre-send check. The cause is one of this package's sentinels or a
// database refusal -- no node is called before the send -- so it is safe to
// name.
// rejectTokenLegBeforeSend drives a two-leg sweep to a signed token leg and
// then makes its pre-send proof fail: the wallet's TRX is gone by a newer
// observation. BroadcastInitial rejects it durably with nothing sent. It
// returns the signed attempt and the rejection as BroadcastInitial reported
// it, and leaves the leg in reconciliation_required with the plan's hold
// still active.
func (f *tronTRC20SweepFixture) rejectTokenLegBeforeSend(t *testing.T) (*PreparedSweepAttempt, error) {
	t.Helper()
	f.reserve(t)
	gasHash := f.broadcastNext(t, "gas_top_up")
	f.topUpLands(t, gasHash)
	f.settle(t)

	ctx := context.Background()
	if _, _, err := f.store.ObserveTronTRC20Balances(ctx, f.itemID(t), f.worker.observation); err != nil {
		t.Fatalf("observe after the top-up: %v", err)
	}
	lease, err := f.executions.ClaimPreparation(
		ctx, tronSweepFixtureOwner, 2*time.Minute, []uuid.UUID{f.blockchainID},
	)
	if err != nil || lease == nil || lease.Kind != "token_transfer" {
		t.Fatalf("claim the token leg: lease=%+v err=%v", lease, err)
	}
	prepared, err := f.executions.PrepareTronSignedAttempt(ctx, *lease, f.worker.planning)
	if err != nil || prepared == nil {
		t.Fatalf("sign the token leg: prepared=%v err=%v", prepared, err)
	}
	// Between signing and sending the wallet's TRX is gone, and a newer
	// observation says so: the leg can no longer pay its own fee.
	f.advanceHead(t)
	f.node.trx[f.deposit.Address()] = big.NewInt(0)
	if _, _, err := f.store.ObserveTronTRC20Balances(ctx, f.itemID(t), f.worker.observation); err != nil {
		t.Fatalf("observe the emptied wallet: %v", err)
	}

	sent := false
	err = f.executions.BroadcastInitial(
		ctx, *prepared, 2*time.Minute, 15*time.Second,
		func(context.Context, []byte) (string, error) {
			sent = true
			return prepared.TxHash, nil
		},
	)
	if sent {
		t.Fatal("a leg that failed its pre-send proof was sent")
	}
	if !errors.Is(err, ErrInitialBroadcastRejected) {
		t.Fatalf("BroadcastInitial() = %v, want ErrInitialBroadcastRejected", err)
	}
	return prepared, err
}

func TestAPreSendRefusalNamesItsCause(t *testing.T) {
	f := newTronTRC20SweepFixture(t)
	_, err := f.rejectTokenLegBeforeSend(t)
	if !strings.Contains(err.Error(), ErrExecutionConflict.Error()) {
		t.Fatalf("the rejection %q does not name the proof that refused it (%q)",
			err, ErrExecutionConflict)
	}
}

func (f *tronTRC20SweepFixture) itemID(t *testing.T) uuid.UUID {
	t.Helper()
	return uuid.MustParse(f.text(t, `
		SELECT id::text FROM evm_sweep_items WHERE blockchain_id = ? AND chain_asset_id = ?
	`, f.blockchainID, f.tokenAsset))
}
