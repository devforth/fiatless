package repositories_test

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/confirmationworker"
	"fiatless/internal/ledger"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm/clause"
)

// writeSweepCanonicalTransfer writes the real canonical evidence for one native
// sweep: the source debit, the treasury credit, and the source-paid fee, using
// the production canonical writer so wallet attribution is resolved exactly as
// it is in production.
func writeSweepCanonicalTransfer(
	t *testing.T,
	fixture preparedFixture,
	txHash string,
	principalAtomic string,
	feeAtomic string,
) {
	t.Helper()
	// The sweep fixture's revision 1 carries an empty manifest, so publish a
	// superseding revision that actually lists the native asset the writer must
	// recognise. Sweep state pins revision 1 and is unaffected.
	revision := publishSweepNativeAllowlistRevision(t, fixture)
	writer, err := canonical.NewWriter(
		fixture.db,
		canonical.WithAddressMode(
			fixture.asset.BlockchainID, canonical.AddressCaseInsensitive,
		),
	)
	if err != nil {
		t.Fatalf("build canonical writer: %v", err)
	}

	source := strings.ToLower(*fixture.wallet.Address)
	treasury := sweepTreasuryAddress
	principal := exactAtomic(t, principalAtomic)
	fee := exactAtomic(t, feeAtomic)
	succeeded := true
	eventTime := time.Now().UTC().Truncate(time.Microsecond)
	eventKey := "evm:" + txHash + ":native:root"

	batch := canonical.Batch{
		BlockchainID: fixture.asset.BlockchainID, AllowlistRevision: revision,
		Source: models.ChainEventSourceNode, Provider: "geth:test",
		Status:          models.ChainEventStatusCanonical,
		Finality:        models.ChainFinalityProvisional,
		ObservedAt:      time.Now().UTC().Truncate(time.Microsecond),
		ObservationMeta: []byte(`{"rpc":"eth_getBlockByNumber","attempt":1}`),
		Transactions: []canonical.Transaction{{
			TxHash: txHash,
			Block: canonical.BlockReference{
				ID:       &fixture.block.ID,
				Position: fixture.block.Position,
				Hash:     *fixture.block.BlockHash,
			},
			TransactionIndex: 0,
			SenderAddress:    &source, RecipientAddress: &treasury,
			Fee: &fee, RawFee: &feeAtomic, Succeeded: &succeeded,
			Metadata: []byte(`{"type":"legacy","nonce":0}`),
			Events: []canonical.Event{{
				EventKey: eventKey, TxID: txHash,
				EventKind:      "evm_native_transfer",
				ObservationKey: *fixture.block.BlockHash + ":" + eventKey,
				EventTime:      &eventTime, Metadata: []byte(`{"path":"root"}`),
				Effects: []canonical.Effect{
					{
						EffectKey: "from:" + source, EffectIndex: 0,
						ChainAssetID: fixture.asset.NativeAssetID, Address: source,
						Amount: principal.Neg(), RawAmount: "-" + principalAtomic,
						Kind:     models.ChainEffectKindBalanceDelta,
						Metadata: []byte(`{"side":"debit"}`),
					},
					{
						EffectKey: "to:" + treasury, EffectIndex: 1,
						ChainAssetID: fixture.asset.NativeAssetID, Address: treasury,
						Amount: principal, RawAmount: principalAtomic,
						Kind:     models.ChainEffectKindBalanceDelta,
						Metadata: []byte(`{"side":"credit"}`),
					},
					{
						EffectKey: "fee:" + source, EffectIndex: 2,
						ChainAssetID: fixture.asset.NativeAssetID, Address: source,
						Amount: fee.Neg(), RawAmount: "-" + feeAtomic,
						Kind:     models.ChainEffectKindFee,
						Metadata: []byte(`{"side":"fee"}`),
					},
				},
			}},
		}},
	}
	if _, err := writer.Write(context.Background(), batch); err != nil {
		t.Fatalf("write canonical sweep transfer: %v", err)
	}
}

// publishSweepNativeAllowlistRevision activates a revision whose manifest lists
// the fixture's native asset, which the canonical writer requires before it will
// accept effects for it.
func publishSweepNativeAllowlistRevision(
	t *testing.T,
	fixture preparedFixture,
) int64 {
	t.Helper()
	const revision = int64(2)
	manifest := fmt.Sprintf(
		`[{"asset_id":"%s","asset_key":"native","standard":"native","amount_model":"atomic_integer","decimals":18,"identity":{"kind":"native"}}]`,
		fixture.asset.NativeAssetID,
	)
	now := time.Now().UTC().Truncate(time.Microsecond)
	if err := fixture.db.Omit(clause.Associations).Create(
		&models.AssetAllowlistRevision{
			BlockchainID: fixture.asset.BlockchainID, Revision: revision,
			Manifest: datatypes.JSON([]byte(manifest)), AssetCount: 1,
			ContentHash: "sha256:" + uuid.NewString(),
			CreatedBy:   "sweep-settlement-test",
			ActivatedAt: now, CreatedAt: now,
		},
	).Error; err != nil {
		t.Fatalf("publish sweep allowlist revision: %v", err)
	}
	return revision
}

func exactAtomic(t *testing.T, atomic string) ledger.ExactAmount {
	t.Helper()
	units, ok := new(big.Int).SetString(atomic, 10)
	if !ok || units.Sign() <= 0 {
		t.Fatalf("invalid atomic amount %q", atomic)
	}
	amount, err := ledger.ExactAmountFromAtomic(units, 18)
	if err != nil {
		t.Fatal(err)
	}
	return amount
}

// TestEVMSweepSettlementPrincipalNetsZeroAndFeePostsOnce is the accounting
// proof for the whole sweep engine.
//
// A sweep moves value between two addresses the same project controls, so its
// principal must debit and credit that project's account equally and net to
// zero. Only the actual network fee leaves the project. Before the ownership
// union landed, the treasury credit was silently dropped because the treasury
// is a signer address rather than a deposit wallet, and a confirmed sweep would
// have shrunk the project ledger by its own principal.
func TestEVMSweepSettlementPrincipalNetsZeroAndFeePostsOnce(t *testing.T) {
	fixture, prepared := seedBroadcastSweep(t)
	const principalAtomic = "500000000000000000" // 0.5
	const feeAtomic = "21000000000000"           // 0.000021

	writeSweepCanonicalTransfer(
		t, fixture, prepared.TxHash, principalAtomic, feeAtomic,
	)

	// Settlement links the canonical transaction and grants role='sweep', which
	// is what lets ingestion admit the treasury side at all.
	linked, err := settleSweepOnce(t, fixture)
	if err != nil {
		t.Fatalf("link canonical sweep transfer: %v", err)
	}
	if !linked.Linked || linked.Settled {
		t.Fatalf("link result = %+v, want linked and unsettled", linked)
	}

	// Confirm through the real confirmation runtime.
	advanceConfirmationCheckpoint(
		t, fixture.db, fixture.checkpoint.ID,
		fixture.block.Position+2, fixture.block.Position+2,
	)
	processor, err := confirmationworker.NewProcessor(
		fixture.db, "sweep-confirmation-worker",
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := processor.ProcessNext(
		context.Background(), fixture.asset.BlockchainID, confirmationTestStream,
	); err != nil {
		t.Fatalf("confirm canonical sweep transfer: %v", err)
	}

	var transaction models.ChainTransaction
	if err := fixture.db.First(&transaction,
		"blockchain_id = ? AND tx_hash = ?",
		fixture.asset.BlockchainID, prepared.TxHash,
	).Error; err != nil {
		t.Fatal(err)
	}
	if transaction.State != models.ChainTransactionStateConfirmed {
		t.Fatalf("canonical sweep transfer state = %s, want confirmed", transaction.State)
	}

	// The accounting proof: principal debit + credit cancel, fee debits once.
	// Only the postings this transaction produced; the fixture funds the account
	// separately with an operator adjustment.
	var postings []models.ProjectAssetPosting
	if err := fixture.db.Raw(`
		SELECT posting.*
		  FROM project_asset_postings AS posting
		  JOIN chain_effects AS effect ON effect.id = posting.chain_effect_id
		  JOIN chain_events AS event
		    ON event.id = effect.event_id
		   AND event.blockchain_id = effect.blockchain_id
		 WHERE event.chain_transaction_id = ?
		 ORDER BY posting.created_at, posting.id
	`, transaction.ID).Scan(&postings).Error; err != nil {
		t.Fatal(err)
	}
	principal := exactAtomic(t, principalAtomic)
	fee := exactAtomic(t, feeAtomic)

	var principalDebits, principalCredits, feeDebits int
	net := big.NewRat(0, 1)
	for _, posting := range postings {
		value := new(big.Rat)
		if _, ok := value.SetString(posting.Amount.String()); !ok {
			t.Fatalf("unparsable posting amount %q", posting.Amount.String())
		}
		switch {
		case posting.Role == models.ProjectAssetPostingRoleNetworkFee:
			if posting.Direction != models.ProjectAssetPostingDirectionDebit ||
				posting.Amount.Cmp(fee) != 0 {
				t.Fatalf("unexpected fee posting %#v", posting)
			}
			feeDebits++
			net.Sub(net, value)
		case posting.Direction == models.ProjectAssetPostingDirectionDebit:
			if posting.Amount.Cmp(principal) != 0 {
				t.Fatalf("unexpected principal debit %#v", posting)
			}
			principalDebits++
			net.Sub(net, value)
		default:
			if posting.Amount.Cmp(principal) != 0 {
				t.Fatalf("unexpected principal credit %#v", posting)
			}
			principalCredits++
			net.Add(net, value)
		}
	}
	if principalDebits != 1 || principalCredits != 1 {
		t.Fatalf(
			"principal postings = %d debit / %d credit, want 1 and 1 (the treasury credit is the one that used to vanish)",
			principalDebits, principalCredits,
		)
	}
	if feeDebits != 1 {
		t.Fatalf("network fee postings = %d, want exactly 1", feeDebits)
	}

	// Project net movement is exactly minus the confirmed network fee.
	wantNet := new(big.Rat)
	if _, ok := wantNet.SetString(fee.String()); !ok {
		t.Fatal("unparsable fee")
	}
	wantNet.Neg(wantNet)
	if net.Cmp(wantNet) != 0 {
		t.Fatalf("project net movement = %s, want %s", net.RatString(), wantNet.RatString())
	}

	// With the fee posted, settlement consumes the hold against that exact
	// posting and closes the leg.
	settled, err := settleSweepOnce(t, fixture)
	if err != nil {
		t.Fatalf("settle confirmed sweep: %v", err)
	}
	if !settled.Settled {
		t.Fatal("settlement did not close the leg after its fee posting existed")
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_fee_reservations
		 WHERE id = ? AND status = 'consumed' AND settlement_posting_id IS NOT NULL
	`, fixture.reservation.ID); got != 1 {
		t.Fatal("fee hold was not consumed against its exact posting")
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_leg_executions
		 WHERE id = ? AND status = 'settled'
	`, prepared.ExecutionID); got != 1 {
		t.Fatal("leg execution did not reach settled")
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_nonce_allocations
		 WHERE evm_sweep_leg_execution_id = ? AND status = 'confirmed'
	`, prepared.ExecutionID); got != 1 {
		t.Fatal("nonce allocation did not reach confirmed")
	}

	// Settling twice must not double-consume anything.
	if _, err := settleSweepOnce(t, fixture); err == nil {
		t.Fatal("a settled leg must not be settled again")
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*)
		  FROM project_asset_postings AS posting
		  JOIN chain_effects AS effect ON effect.id = posting.chain_effect_id
		  JOIN chain_events AS event
		    ON event.id = effect.event_id
		   AND event.blockchain_id = effect.blockchain_id
		 WHERE event.chain_transaction_id = ?
	`, transaction.ID); got != int64(len(postings)) {
		t.Fatal("replayed settlement wrote additional postings")
	}
}
