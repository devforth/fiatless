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
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func writeSweepCanonicalTransfer(
	t *testing.T,
	fixture preparedFixture,
	txHash string,
	principalAtomic string,
	feeAtomic string,
) {
	t.Helper()
	writeSweepCanonicalTransferAtBlock(
		t, fixture, fixture.block, txHash, principalAtomic, feeAtomic,
	)
}

// Two transactions in one block would both sit at index 0, which production never produces.
func writeSweepCanonicalTransferAtBlock(
	t *testing.T,
	fixture preparedFixture,
	block models.ChainBlock,
	txHash string,
	principalAtomic string,
	feeAtomic string,
) {
	t.Helper()
	writeSweepCanonicalNativeTransfer(t, sweepCanonicalTransfer{
		db: fixture.db, asset: fixture.asset, block: block, txHash: txHash,
		sender: strings.ToLower(*fixture.wallet.Address), recipient: sweepTreasuryAddress,
		principalAtomic: principalAtomic, feeAtomic: feeAtomic,
	})
}

type sweepCanonicalTransfer struct {
	db              *gorm.DB
	asset           outboundAssetFixture
	block           models.ChainBlock
	txHash          string
	sender          string
	recipient       string
	principalAtomic string
	feeAtomic       string
}

func writeSweepCanonicalNativeTransfer(
	t *testing.T,
	transfer sweepCanonicalTransfer,
) {
	t.Helper()
	// Revision 1 has an empty manifest and the writer needs the native asset listed; sweep state stays on 1.
	revision := publishSweepNativeAllowlistRevision(t, transfer.db, transfer.asset)
	writer, err := canonical.NewWriter(
		transfer.db,
		canonical.WithAddressMode(
			transfer.asset.BlockchainID, canonical.AddressCaseInsensitive,
		),
	)
	if err != nil {
		t.Fatalf("build canonical writer: %v", err)
	}

	block := transfer.block
	txHash := transfer.txHash
	source := strings.ToLower(transfer.sender)
	treasury := strings.ToLower(transfer.recipient)
	principalAtomic := transfer.principalAtomic
	feeAtomic := transfer.feeAtomic
	principal := exactAtomic(t, principalAtomic)
	fee := exactAtomic(t, feeAtomic)
	succeeded := true
	eventTime := time.Now().UTC().Truncate(time.Microsecond)
	eventKey := "evm:" + txHash + ":native:root"

	batch := canonical.Batch{
		BlockchainID: transfer.asset.BlockchainID, AllowlistRevision: revision,
		Source: models.ChainEventSourceNode, Provider: "geth:test",
		Status:          models.ChainEventStatusCanonical,
		Finality:        models.ChainFinalityProvisional,
		ObservedAt:      time.Now().UTC().Truncate(time.Microsecond),
		ObservationMeta: []byte(`{"rpc":"eth_getBlockByNumber","attempt":1}`),
		Transactions: []canonical.Transaction{{
			TxHash: txHash,
			Block: canonical.BlockReference{
				ID:       &block.ID,
				Position: block.Position,
				Hash:     *block.BlockHash,
			},
			TransactionIndex: 0,
			SenderAddress:    &source, RecipientAddress: &treasury,
			Fee: &fee, RawFee: &feeAtomic, Succeeded: &succeeded,
			Metadata: []byte(`{"type":"legacy","nonce":0}`),
			Events: []canonical.Event{{
				EventKey: eventKey, TxID: txHash,
				EventKind:      "evm_native_transfer",
				ObservationKey: *block.BlockHash + ":" + eventKey,
				EventTime:      &eventTime, Metadata: []byte(`{"path":"root"}`),
				Effects: []canonical.Effect{
					{
						EffectKey: "from:" + source, EffectIndex: 0,
						ChainAssetID: transfer.asset.NativeAssetID, Address: source,
						Amount: principal.Neg(), RawAmount: "-" + principalAtomic,
						Kind:     models.ChainEffectKindBalanceDelta,
						Metadata: []byte(`{"side":"debit"}`),
					},
					{
						EffectKey: "to:" + treasury, EffectIndex: 1,
						ChainAssetID: transfer.asset.NativeAssetID, Address: treasury,
						Amount: principal, RawAmount: principalAtomic,
						Kind:     models.ChainEffectKindBalanceDelta,
						Metadata: []byte(`{"side":"credit"}`),
					},
					{
						EffectKey: "fee:" + source, EffectIndex: 2,
						ChainAssetID: transfer.asset.NativeAssetID, Address: source,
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

func publishSweepNativeAllowlistRevision(
	t *testing.T,
	db *gorm.DB,
	asset outboundAssetFixture,
) int64 {
	t.Helper()
	const revision = int64(2)
	manifest := fmt.Sprintf(
		`[{"asset_id":"%s","asset_key":"native","standard":"native","amount_model":"atomic_integer","decimals":18,"identity":{"kind":"native"}}]`,
		asset.NativeAssetID,
	)
	now := time.Now().UTC().Truncate(time.Microsecond)
	if err := db.Clauses(clause.OnConflict{DoNothing: true}).
		Omit(clause.Associations).Create(
		&models.AssetAllowlistRevision{
			BlockchainID: asset.BlockchainID, Revision: revision,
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

func TestEVMSweepSettlementPrincipalNetsZeroAndFeePostsOnce(t *testing.T) {
	t.Parallel()
	fixture, prepared := seedBroadcastSweep(t)
	const principalAtomic = "500000000000000000" // 0.5
	const feeAtomic = "21000000000000"           // 0.000021

	writeSweepCanonicalTransfer(
		t, fixture, prepared.TxHash, principalAtomic, feeAtomic,
	)

	// Link before confirming: role='sweep' is what lets ingestion admit the treasury side.
	linked, err := settleSweepOnce(t, fixture)
	if err != nil {
		t.Fatalf("link canonical sweep transfer: %v", err)
	}
	if !linked.Linked || linked.Settled {
		t.Fatalf("link result = %+v, want linked and unsettled", linked)
	}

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

	// Only this transaction's postings: the fixture funds the account with a separate adjustment.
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

	wantNet := new(big.Rat)
	if _, ok := wantNet.SetString(fee.String()); !ok {
		t.Fatal("unparsable fee")
	}
	wantNet.Neg(wantNet)
	if net.Cmp(wantNet) != 0 {
		t.Fatalf("project net movement = %s, want %s", net.RatString(), wantNet.RatString())
	}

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
