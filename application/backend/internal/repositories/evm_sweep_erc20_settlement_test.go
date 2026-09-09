package repositories_test

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/canonical"
	chainevm "fiatless/internal/chainsync/evm"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/confirmationworker"
	"fiatless/internal/evmsweep"
	"fiatless/internal/ledger"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// The two legs' network fees. Both are comfortably under the shared hold the
// planner froze; the point of this test is the settlement wiring, and a fee at
// the ceiling would only re-prove ErrSweepFeeExceedsHold.
const (
	erc20SweepTopUpFeeAtomic = "21000"
	erc20SweepTokenFeeAtomic = "65000"
)

// erc20SweepLeg is one row of the plan the two-leg fixture committed.
type erc20SweepLeg struct {
	ID          uuid.UUID          `gorm:"column:id"`
	Kind        string             `gorm:"column:kind"`
	Ordinal     int16              `gorm:"column:ordinal"`
	FromAddress string             `gorm:"column:from_address"`
	ToAddress   string             `gorm:"column:to_address"`
	ValueAtomic ledger.ExactAmount `gorm:"column:value_atomic"`
}

func erc20SweepPlanLegs(t *testing.T, fixture twoLegSigningFixture) []erc20SweepLeg {
	t.Helper()
	var legs []erc20SweepLeg
	if err := fixture.db.Raw(`
		SELECT id, kind, ordinal, from_address, to_address, value_atomic
		  FROM evm_sweep_erc20_plan_legs
		 WHERE erc20_plan_id = ? ORDER BY ordinal
	`, fixture.planID).Scan(&legs).Error; err != nil {
		t.Fatal(err)
	}
	if len(legs) != 2 {
		t.Fatalf("plan has %d legs, want 2", len(legs))
	}
	return legs
}

// erc20SweepTokenAmount is how many tokens the plan decided to sweep.
//
// It is NOT the token leg's value_atomic: a token transfer is a contract call
// whose native value is zero, and the amount lives in its calldata. Reading the
// leg would have produced a canonical transfer of zero tokens — which decodes to
// an event with no effects, so the sweep would have looked settled with nothing
// moved.
func erc20SweepTokenAmount(t *testing.T, fixture twoLegSigningFixture) *big.Int {
	t.Helper()
	var raw string
	if err := fixture.db.Raw(`
		SELECT token_amount_atomic::text FROM evm_sweep_erc20_plans WHERE id = ?
	`, fixture.planID).Scan(&raw).Error; err != nil {
		t.Fatal(err)
	}
	amount, ok := new(big.Int).SetString(raw, 10)
	if !ok || amount.Sign() <= 0 {
		t.Fatalf("the plan sweeps %q tokens, so this test would prove nothing", raw)
	}
	return amount
}

// erc20SweepTokenContract reads the contract the fixture's token asset is bound
// to, so the decoder and the asset row cannot drift apart.
func erc20SweepTokenContract(t *testing.T, fixture twoLegSigningFixture) string {
	t.Helper()
	var contract string
	if err := fixture.db.Raw(`
		SELECT identity->>'contract_address' FROM chain_assets WHERE id = ?
	`, fixture.asset.TokenAssetID).Scan(&contract).Error; err != nil {
		t.Fatal(err)
	}
	if contract == "" {
		t.Fatal("the fixture's token asset carries no contract address")
	}
	return contract
}

// publishSweepERC20AllowlistRevision activates a revision listing BOTH assets a
// two-leg sweep touches. The canonical writer refuses an effect whose asset the
// active manifest does not name, and the sweep's own state pins revision 1.
func publishSweepERC20AllowlistRevision(
	t *testing.T, fixture twoLegSigningFixture, contract string,
) int64 {
	t.Helper()
	const revision = int64(2)
	manifest := fmt.Sprintf(`[
		{"asset_id":"%s","asset_key":"native","standard":"native","amount_model":"atomic_integer","decimals":18,"identity":{"kind":"native"}},
		{"asset_id":"%s","asset_key":"evm:erc20:%s","standard":"evm_erc20","amount_model":"atomic_integer","decimals":6,"identity":{"contract_address":"%s"}}
	]`, fixture.asset.NativeAssetID, fixture.asset.TokenAssetID, contract, contract)
	now := time.Now().UTC().Truncate(time.Microsecond)
	if err := fixture.db.Omit(clause.Associations).Create(
		&models.AssetAllowlistRevision{
			BlockchainID: fixture.asset.BlockchainID, Revision: revision,
			Manifest: datatypes.JSON([]byte(manifest)), AssetCount: 2,
			ContentHash: "sha256:" + uuid.NewString(),
			CreatedBy:   "erc20-sweep-settlement-test",
			ActivatedAt: now, CreatedAt: now,
		},
	).Error; err != nil {
		t.Fatalf("publish the two-asset allowlist revision: %v", err)
	}

	// ADOPT it in the same breath. lockPlanningAuthority requires the asset
	// state, the session and the checkpoint to all sit on the NEWEST activated
	// revision, so a revision that is published and not adopted refuses every
	// execution claim on the chain — the outage this codebase already knows
	// about, and the reason publish and adopt are one step here too.
	if err := fixture.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`
			UPDATE chain_asset_states SET allowlist_revision = ?,
			       updated_at = clock_timestamp()
			 WHERE blockchain_id = ?
		`, revision, fixture.asset.BlockchainID).Error; err != nil {
			return err
		}
		if err := tx.Exec(`
			UPDATE chain_sync_checkpoints SET allowlist_revision = ?,
			       updated_at = clock_timestamp()
			 WHERE blockchain_id = ?
		`, revision, fixture.asset.BlockchainID).Error; err != nil {
			return err
		}
		return tx.Exec(`
			UPDATE evm_sweep_sessions SET allowlist_revision = ?,
			       updated_at = clock_timestamp()
			 WHERE blockchain_id = ? AND status = 'planned'
		`, revision, fixture.asset.BlockchainID).Error
	}); err != nil {
		t.Fatalf("adopt the two-asset allowlist revision: %v", err)
	}
	return revision
}

// writeSweepCanonicalEVMTransaction decodes one observation with the production
// EVM decoder and writes it with the production canonical writer, so the effects
// this sweep settles against are the ones ingestion would really have produced.
func writeSweepCanonicalEVMTransaction(
	t *testing.T,
	fixture twoLegSigningFixture,
	block models.ChainBlock,
	revision int64,
	contract string,
	observation chainevm.Observation,
) {
	t.Helper()
	nativeDecimals, tokenDecimals := uint8(18), uint8(6)
	decoder, err := chainevm.NewDecoder(
		chainevm.Asset{ChainAssetID: fixture.asset.NativeAssetID, Decimals: nativeDecimals},
		map[string]chainevm.Asset{
			contract: {ChainAssetID: fixture.asset.TokenAssetID, Decimals: tokenDecimals},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decoder.Decode(observation)
	if err != nil {
		t.Fatalf("decode the sweep observation: %v", err)
	}
	eventTime := time.Now().UTC().Truncate(time.Microsecond)
	transaction, err := scan.CanonicalTransaction(
		decoded, &block.ID, &eventTime, "node:geth:test")
	if err != nil {
		t.Fatal(err)
	}
	writer, err := canonical.NewWriter(
		fixture.db,
		canonical.WithAddressMode(
			fixture.asset.BlockchainID, canonical.AddressCaseInsensitive),
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write(context.Background(), canonical.Batch{
		BlockchainID: fixture.asset.BlockchainID, AllowlistRevision: revision,
		Source: models.ChainEventSourceNode, Provider: "geth:test",
		Status:          models.ChainEventStatusCanonical,
		Finality:        models.ChainFinalityProvisional,
		ObservedAt:      time.Now().UTC().Truncate(time.Microsecond),
		ObservationMeta: []byte(`{"rpc":"eth_getBlockByNumber","attempt":1}`),
		Transactions:    []canonical.Transaction{transaction},
	}); err != nil {
		t.Fatalf("write the canonical sweep transaction: %v", err)
	}
}

// erc20SweepUint256 renders an atomic amount as one ABI word.
func erc20SweepUint256(value *big.Int) string {
	return evmConvergenceUint256Word(value.Text(16))
}

// liveSweepNonceObservation pairs the pending nonce with the checkpoint as it
// stands NOW.
//
// signingNonceObservation copies the checkpoint version the balance observation
// was taken at, and PrepareSignedAttempt requires the nonce reading to name the
// CURRENT one — rightly: a pending nonce read against a superseded view of the
// chain is not evidence about the account that is about to sign. Every
// confirmation drain bumps that version, so the second leg of a two-leg plan is
// always signed against a newer checkpoint than the first.
func liveSweepNonceObservation(
	t *testing.T, fixture twoLegSigningFixture, lease evmsweep.PreparationLease,
) evmsweep.PendingNonceObservation {
	t.Helper()
	// Built from the checkpoint's CURRENT confirmed reference, not from the
	// plan's observation. The two are the same block only until the chain moves,
	// and it must move between a two-leg plan's legs.
	return currentReferenceNonceObservation(t, fixture, lease, 0)
}

// broadcastNextSweepLeg claims, signs and broadcasts one leg and returns the
// signed attempt. It is the whole front half of a leg's life.
func broadcastNextSweepLeg(
	t *testing.T, fixture twoLegSigningFixture, wantKind string,
) evmsweep.PreparedSweepAttempt {
	t.Helper()
	lease, err := fixture.store.ClaimPreparation(
		t.Context(), "erc20-settlement-worker", time.Minute,
		[]uuid.UUID{fixture.asset.BlockchainID},
	)
	if err != nil {
		t.Fatalf("claim the %s leg: %v", wantKind, err)
	}
	if lease.Kind != wantKind {
		t.Fatalf("claimed a %s leg, want %s", lease.Kind, wantKind)
	}
	prepared, err := fixture.store.PrepareSignedAttempt(
		t.Context(), *lease, liveSweepNonceObservation(t, fixture, *lease),
	)
	if err != nil {
		t.Fatalf("sign the %s leg: %v", wantKind, err)
	}
	if err := fixture.store.BroadcastInitial(
		t.Context(), *prepared, 30*time.Second, time.Second,
		func(context.Context, []byte) (string, error) { return prepared.TxHash, nil },
	); err != nil {
		t.Fatalf("broadcast the %s leg: %v", wantKind, err)
	}
	return *prepared
}

// confirmSweepChain drains the real confirmation runtime until it has nothing
// left, so a settlement never depends on how many transactions are pending.
func confirmSweepChain(t *testing.T, fixture twoLegSigningFixture, position int64) {
	t.Helper()
	// The checkpoint has to stay usable for the NEXT leg, not only confirm this
	// one. Two invariants pin it: scanner_lag must be zero (observed =
	// next - 1), and the count policy's reference block, next_position minus the
	// required confirmations, must be a canonical block that exists. Overshoot
	// either and the following claim or signature fails for a reason that has
	// nothing to do with what this test proves.
	advanceConfirmationCheckpoint(
		t, fixture.db, fixture.checkpoint.ID, position+1, position)
	processor, err := confirmationworker.NewProcessor(
		fixture.db, "erc20-sweep-confirmation-worker")
	if err != nil {
		t.Fatal(err)
	}
	for range 8 {
		err := processor.ProcessNext(
			context.Background(), fixture.asset.BlockchainID, confirmationTestStream)
		if err != nil {
			return
		}
	}
}

// settleSweepLeg runs the settlement and confirmation loops against each other
// until the claimed leg is settled, which is what the lane's independent
// schedules do in production.
//
// Two passes are the NORMAL case, not a retry: canonical ingestion only posts
// effects for a project that already owns the transaction, and it is settlement
// that grants that ownership. So the first pass links, the next confirmation
// drain posts the treasury side and the fee, and the pass after that consumes
// the hold against that exact posting.
func settleSweepLeg(
	t *testing.T, fixture twoLegSigningFixture, leg string, position int64,
) evmsweep.SweepSettlementResult {
	t.Helper()
	var result evmsweep.SweepSettlementResult
	for range 4 {
		confirmSweepChain(t, fixture, position)
		settled, err := fixture.store.SettleNextCanonicalSweep(
			t.Context(), "erc20-settlement-worker",
			[]uuid.UUID{fixture.asset.BlockchainID},
		)
		if err != nil {
			t.Fatalf("settle the %s leg: %v", leg, err)
		}
		result.Linked = result.Linked || settled.Linked
		result.ExecutionID, result.ChainTransactionID = settled.ExecutionID, settled.ChainTransactionID
		if settled.Settled {
			result.Settled = true
			return result
		}
	}
	t.Fatalf("the %s leg never settled: %+v", leg, result)
	return result
}

// TestEVMSweepERC20SettlesBothLegsIncludingItsGasTopUp takes one ERC-20 sweep
// from claim to settlement.
//
// A token sweep is TWO transactions from two different accounts: the treasury
// tops the deposit address up with gas, then the deposit address transfers the
// tokens. Nothing else in the suite settles that pair, and each half posts
// differently — the top-up's fee is charged to the treasury and its principal is
// an internal native movement, while the token leg's fee is charged to the
// deposit address and its principal moves a different asset entirely.
//
// The shared fee hold is the invariant that ties them together: it is consumed
// exactly once, only after BOTH legs have charged their fee against a real
// canonical posting.
func TestEVMSweepERC20SettlesBothLegsIncludingItsGasTopUp(t *testing.T) {
	fixture := newTwoLegSigningFixture(t)
	contract := erc20SweepTokenContract(t, fixture)
	revision := publishSweepERC20AllowlistRevision(t, fixture, contract)
	legs := erc20SweepPlanLegs(t, fixture)
	source := strings.ToLower(*fixture.wallet.Address)
	treasury := sweepTreasuryAddress
	// The token side needs a project account of its own; the fixture opens only
	// the native one, which pays the fees.
	createOutboundAccount(t, fixture.db, fixture.asset, fixture.asset.TokenAssetID)

	// ── Leg 0: the treasury pays the deposit address's gas ──────────────────
	topUp := broadcastNextSweepLeg(t, fixture, "gas_top_up")
	topUpTo := source
	writeSweepCanonicalEVMTransaction(t, fixture, fixture.block, revision, contract, chainevm.Observation{
		TxHash: topUp.TxHash, BlockHash: *fixture.block.BlockHash,
		BlockNumber: uint64(fixture.block.Position), TransactionIndex: 0,
		From: treasury, To: &topUpTo,
		ValueAtomic: legs[0].ValueAtomic.Coefficient().String(),
		FeeAtomic:   erc20SweepTopUpFeeAtomic, Input: "0x", Succeeded: true,
	})
	settled := settleSweepLeg(t, fixture, "gas top-up", fixture.block.Position)
	if !settled.Linked {
		t.Fatalf("gas top-up settlement = %+v, want linked", settled)
	}
	// One leg of two: the hold still has the token transfer's fee to cover.
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_fee_reservations
		 WHERE evm_sweep_item_id = ? AND status = 'active'
	`, fixture.item.ID); got != 1 {
		t.Fatal("the shared fee hold was closed before the token leg ran")
	}

	// ── The gap between the legs ────────────────────────────────────────────
	//
	// The chain moves on while the top-up confirms — it must, because a
	// transaction cannot be included in a block that was already the confirmed
	// reference when it was signed. That gap is what ages the plan's fee quote
	// and balance observation past every window a sweep policy may set, so the
	// token leg is prepared against a FRESH reading of the same address instead:
	// see validateDependentTokenLegEvidence. Without it this leg is unsignable
	// forever with treasury gas already delivered.
	tokenBlock := advanceERC20FreshnessReference(t, fixture.erc20ObservationFixture, 1)
	if _, _, err := fixture.erc20ObservationFixture.store.ObserveERC20Balances(
		t.Context(), fixture.item.ID,
		erc20ObservationNetwork(
			t, fixture.erc20ObservationFixture, "erc20-settlement-rpc",
			&fakeERC20BalanceNode{
				chainID:       big.NewInt(8453),
				tokenBalance:  big.NewInt(2_000_000),
				nativeBalance: new(big.Int).SetUint64(1_000_000_000_000_000_000),
			},
		),
	); err != nil {
		t.Fatalf("re-observe the source after its top-up settled: %v", err)
	}

	// ── Leg 1: the deposit address transfers the tokens to the treasury ─────
	transfer := broadcastNextSweepLeg(t, fixture, "token_transfer")
	tokenAmount := erc20SweepTokenAmount(t, fixture)
	transferTo := contract
	writeSweepCanonicalEVMTransaction(t, fixture, tokenBlock, revision, contract, chainevm.Observation{
		TxHash: transfer.TxHash, BlockHash: *tokenBlock.BlockHash,
		BlockNumber: uint64(tokenBlock.Position), TransactionIndex: 1,
		From: source, To: &transferTo, ValueAtomic: "0",
		FeeAtomic: erc20SweepTokenFeeAtomic, Input: "0x", Succeeded: true,
		Logs: []chainevm.LogObservation{{
			ContractAddress: contract, LogIndex: 0,
			Topics: []string{
				chainevm.ERC20TransferTopic,
				evmConvergenceAddressTopic(source),
				evmConvergenceAddressTopic(treasury),
			},
			Data: erc20SweepUint256(tokenAmount),
		}},
	})
	settleSweepLeg(t, fixture, "token transfer", tokenBlock.Position)
	// One more drain. The treasury owns no deposit wallet, so ingestion can only
	// post the credit side of a sweep once the link exists — and the link is
	// written by the settlement that just ran. In the lane these are two
	// independent loops and the next confirmation tick picks it up; here it has
	// to be asked for, or the accounting below would assert against a ledger
	// that is missing the whole point of the transfer.
	confirmSweepChain(t, fixture, tokenBlock.Position)

	// ── What the pair must leave behind ─────────────────────────────────────
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_leg_executions
		 WHERE evm_sweep_item_id = ? AND status = 'settled'
	`, fixture.item.ID); got != 2 {
		t.Fatalf("settled leg executions = %d, want both", got)
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_fee_reservations
		 WHERE evm_sweep_item_id = ? AND status = 'consumed'
		   AND settlement_posting_id IS NOT NULL
	`, fixture.item.ID); got != 1 {
		t.Fatal("the shared fee hold was not consumed against its exact posting")
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_fee_settlements AS settlement
		  JOIN evm_sweep_fee_reservations AS reservation
		    ON reservation.id = settlement.fee_reservation_id
		 WHERE reservation.evm_sweep_item_id = ?
	`, fixture.item.ID); got != 2 {
		t.Fatalf("fee settlements = %d, want one per leg", got)
	}

	// The token principal nets to zero across the project: the deposit address
	// and the treasury are both its own. Only the two network fees leave.
	assertSweepPostingsNet(t, fixture, topUp.TxHash, transfer.TxHash, tokenAmount)
}

// assertSweepPostingsNet is the accounting half of the proof: a sweep moves
// value between two addresses one project controls, so its principal must cancel
// on both assets and only the fees may reduce the project's balance.
func assertSweepPostingsNet(
	t *testing.T,
	fixture twoLegSigningFixture,
	topUpHash, transferHash string,
	tokenAmount *big.Int,
) {
	t.Helper()
	var rows []struct {
		ChainAssetID uuid.UUID `gorm:"column:chain_asset_id"`
		Direction    string    `gorm:"column:direction"`
		Role         string    `gorm:"column:role"`
		Amount       string    `gorm:"column:amount"`
	}
	if err := fixture.db.Raw(`
		SELECT posting.chain_asset_id, posting.direction, posting.role,
		       posting.amount::text AS amount
		  FROM project_asset_postings AS posting
		  JOIN chain_effects AS effect ON effect.id = posting.chain_effect_id
		  JOIN chain_events AS event
		    ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
		  JOIN chain_transactions AS transaction
		    ON transaction.id = event.chain_transaction_id
		 WHERE transaction.tx_hash IN (?, ?)
	`, topUpHash, transferHash).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}

	// The expected token movement, as the ledger stores it: atomic units scaled
	// by the asset's six decimals.
	wantToken := new(big.Rat).SetFrac(
		tokenAmount, new(big.Int).Exp(big.NewInt(10), big.NewInt(6), nil))

	native := new(big.Rat)
	token := new(big.Rat)
	fees, tokenDebits, tokenCredits := 0, 0, 0
	for _, row := range rows {
		value, ok := new(big.Rat).SetString(row.Amount)
		if !ok {
			t.Fatalf("unparsable posting amount %q", row.Amount)
		}
		debit := row.Direction == string(models.ProjectAssetPostingDirectionDebit)
		if debit {
			value.Neg(value)
		}
		if row.Role == string(models.ProjectAssetPostingRoleNetworkFee) {
			fees++
		}
		if row.ChainAssetID == fixture.asset.TokenAssetID {
			if new(big.Rat).Abs(value).Cmp(wantToken) != 0 {
				t.Fatalf("token posting of %s, want the swept %s",
					value.RatString(), wantToken.RatString())
			}
			if debit {
				tokenDebits++
			} else {
				tokenCredits++
			}
			token.Add(token, value)
			continue
		}
		native.Add(native, value)
	}
	if fees != 2 {
		t.Fatalf("network fee postings = %d, want one per leg", fees)
	}
	// Counted, not just netted. Zero token postings also net to zero, so a lane
	// that dropped BOTH sides of the transfer would pass a net-only assertion —
	// and dropping the credit alone is the exact failure this guards.
	if tokenDebits != 1 || tokenCredits != 1 {
		t.Fatalf("token postings = %d debit / %d credit, want 1 and 1 (the "+
			"treasury credit is the side that silently vanishes)",
			tokenDebits, tokenCredits)
	}
	if token.Sign() != 0 {
		t.Fatalf("token principal netted %s, want 0", token.RatString())
	}

	// Native movement is exactly minus the two fees: the top-up's principal is
	// an internal transfer between two addresses the project owns.
	want := new(big.Rat)
	for _, atomic := range []string{erc20SweepTopUpFeeAtomic, erc20SweepTokenFeeAtomic} {
		fee, ok := new(big.Rat).SetString(atomic)
		if !ok {
			t.Fatalf("unparsable fee %q", atomic)
		}
		want.Sub(want, fee.Quo(fee, new(big.Rat).SetInt(
			new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil))))
	}
	if native.Cmp(want) != 0 {
		t.Fatalf("native movement = %s, want %s (minus both fees only)",
			native.RatString(), want.RatString())
	}
	if tokenAmount.Sign() <= 0 {
		t.Fatal("the fixture swept no tokens, so this proves nothing")
	}
}
