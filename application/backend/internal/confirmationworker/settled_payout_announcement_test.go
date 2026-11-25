package confirmationworker

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"fiatless/internal/solanaoutbound"
	"fiatless/internal/testutil"
	"fiatless/internal/xrploutbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A lane that links its payout to its transaction as it settles, after the transaction confirmed (XRPL, Solana,
// Bitcoin): what the flows below need of it.
type SettlingPayoutLane struct {
	DB                                  *gorm.DB
	Stream                              string
	BlockchainID, AssetID, WithdrawalID uuid.UUID
	Treasury, AddressType               string
	// The sender the scanner stores; empty on Bitcoin, which names none.
	Sender string
	// Claims, signs and sends the payout; returns its transaction's hash and the fee it pays, as a decimal and raw.
	Send func(t *testing.T) (txHash, fee, rawFee string)
	// What the landed transaction moved, as the family's decoder records it.
	Record func(t *testing.T, transactionID uuid.UUID)
	// Settles the payout, after whatever its family reads first.
	Settle func(t *testing.T)
}

// A payout to one of the install's customer addresses holds its transaction's confirmation until it settles, then is
// announced once, as getTransaction reports it; the customer's credit posts at confirmation. A payout to an outside
// address is followed by its withdrawal.* events alone.
func AssertAPayoutIsAnnouncedOnceItSettles(t *testing.T, lane SettlingPayoutLane, customer bool) {
	t.Helper()
	var walletID uuid.UUID
	if customer {
		walletID = addPayoutCustomer(t, lane)
	}
	transactionID := landSettlingPayout(t, lane)
	read := lateLinkFixture{db: lane.DB, transactionID: transactionID}
	drainSettlingLane(t, lane)
	if events := transactionEvents(t, read, ""); len(events) != 0 {
		t.Fatalf("at confirmation, before the payout settled: events %+v, want none", events)
	}
	if customer {
		var credits int64
		if err := lane.DB.Raw(`
			SELECT count(*) FROM project_asset_postings AS posting
			  JOIN chain_effects AS effect ON effect.id = posting.chain_effect_id
			 WHERE effect.wallet_id = ?`, walletID).Scan(&credits).Error; err != nil {
			t.Fatal(err)
		}
		if credits != 1 {
			t.Fatalf("the customer's credit postings at confirmation = %d, want 1", credits)
		}
	}
	lane.Settle(t)
	drainSettlingLane(t, lane)
	assertWithdrawalConfirmed(t, lane.DB, lane.WithdrawalID)
	events := transactionEvents(t, read, "")
	if !customer {
		if len(events) != 0 {
			t.Fatalf("a payout to an outside address: events %+v, want none", events)
		}
	} else if reported := getTransactionAmounts(t, read); len(events) != 1 || events[0].Type != "transaction.confirmed" ||
		events[0].Generation != 1 || !reflect.DeepEqual(events[0].Amounts, reported) {
		t.Fatalf("events %+v, want one transaction.confirmed of generation 1 carrying getTransaction's %v",
			events, reported)
	}
	if idle := drainSettlingLane(t, lane); idle.Processed != 0 {
		t.Fatalf("an idle drain processed %d, want nothing left to claim", idle.Processed)
	}
}

// A payout's transaction a reorganisation reverts, while detected or once confirmed, and that is included again: the
// revert takes back nothing, as nothing was announced, and once it confirms again and the payout has settled it is
// announced as getTransaction reports it, to an outside address too.
func AssertARevertedPayoutIsAnnouncedOnceItSettles(t *testing.T, lane SettlingPayoutLane, customer, confirmFirst bool) {
	t.Helper()
	if customer {
		addPayoutCustomer(t, lane)
	}
	transactionID := landSettlingPayout(t, lane)
	if confirmFirst {
		drainSettlingLane(t, lane)
	}
	projectCanonicalOrphan(t, lane.DB, transactionID, "settling-reorg")
	reincludeTron(t, lane.DB, transactionID)
	drainSettlingLane(t, lane)
	lane.Settle(t)
	drainSettlingLane(t, lane)
	assertWithdrawalConfirmed(t, lane.DB, lane.WithdrawalID)

	read := lateLinkFixture{db: lane.DB, transactionID: transactionID}
	var generation int64
	if err := lane.DB.Raw(`SELECT canonicality_generation FROM chain_transactions WHERE id = ?`,
		transactionID).Scan(&generation).Error; err != nil {
		t.Fatal(err)
	}
	reported := getTransactionAmounts(t, read)
	events := transactionEvents(t, read, "")
	if len(events) != 2 || events[0].Type != "transaction.reverted" || events[0].Amounts != nil ||
		events[0].Wallets != nil {
		t.Fatalf("events %+v, want a revert that takes nothing back, then a confirmation", events)
	}
	if last := events[1]; last.Type != "transaction.confirmed" || last.Generation != generation ||
		!reflect.DeepEqual(last.Amounts, reported) {
		t.Fatalf("the last event %+v, want a transaction.confirmed of generation %d carrying %v",
			last, generation, reported)
	}
	ends := testutil.MerchantEndStates(t, lane.DB, "chain_transaction", transactionID.String())
	if !reflect.DeepEqual(ends, []string{"transaction.confirmed/confirmed"}) {
		t.Fatalf("a merchant ends at %v", ends)
	}
}

// The payout's destination as a customer address asking for its asset; the network must have no wallets yet.
func addPayoutCustomer(t *testing.T, lane SettlingPayoutLane) uuid.UUID {
	t.Helper()
	metaID, walletID, depositID := uuid.New(), uuid.New(), uuid.New()
	mustExec(t, lane.DB, `INSERT INTO wallet_meta (id, main_wallet, blockchain_id) VALUES (?, ?, ?)`,
		metaID, lane.Treasury, lane.BlockchainID)
	mustExec(t, lane.DB, `
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
		SELECT ?::uuid, ?, ?::uuid, 0, 'm/0', now(), now() UNION ALL
		SELECT ?::uuid, destination_address, ?::uuid, 1, 'm/1', now(), now() FROM withdrawals WHERE id = ?`,
		uuid.New(), lane.Treasury, metaID, walletID, metaID, lane.WithdrawalID)
	mustExec(t, lane.DB, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, requested_address_type, actual_address_type,
			address, status, next_attempt_at, completed_at, requested_by)
		SELECT ?, blockchain_id, ?, 'own-customer', ?, ?, destination_address, 'active', NULL, now(), 'settling-test'
		  FROM withdrawals WHERE id = ?`, depositID, walletID, lane.AddressType, lane.AddressType, lane.WithdrawalID)
	mustExec(t, lane.DB, `
		INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision)
		SELECT ?, state.blockchain_id, state.chain_asset_id, state.allowlist_revision
		  FROM chain_asset_states AS state WHERE state.chain_asset_id = ?`, depositID, lane.AssetID)
	return walletID
}

// The payout's transaction as the live scanner stores it, detected in a block past the checkpoint, and the scanner
// then past its count. Recorded effects at a customer address are named by the writer's own trigger.
func landSettlingPayout(t *testing.T, lane SettlingPayoutLane) uuid.UUID {
	t.Helper()
	txHash, fee, rawFee := lane.Send(t)
	var position int64
	if err := lane.DB.Raw(`SELECT next_position FROM chain_sync_checkpoints WHERE blockchain_id = ? AND stream = ?`,
		lane.BlockchainID, lane.Stream).Scan(&position).Error; err != nil || position == 0 {
		t.Fatalf("read the checkpoint: %d (%v)", position, err)
	}
	blockHash, blockID := "0x"+strings.Repeat("5d", 32), uuid.New()
	mustExec(t, lane.DB, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status, finality)
		VALUES (?, ?, ?, ?, ?, now(), 'canonical', 'provisional')`,
		blockID, lane.BlockchainID, position, blockHash, "0x"+strings.Repeat("5e", 32))
	policyID, required, version := confirmationPolicyHead(t, lane.DB, lane.BlockchainID)
	transactionID := uuid.New()
	mustExec(t, lane.DB, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state, succeeded,
			sender_address, fee, raw_fee, effective_policy_id, effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count, remaining_confirmation_count, progress_percent,
			confirmation_calculated_at, scanner_stale)
		VALUES (?, ?, ?, ?, ?, ?, 'detected', true, NULLIF(?, ''), ?::numeric, ?, ?, ?, 'count', ?, 0, ?, 0, now(), false)`,
		transactionID, lane.BlockchainID, txHash, blockID, position, blockHash, lane.Sender, fee, rawFee,
		policyID, version, required, required)
	lane.Record(t, transactionID)
	mustExec(t, lane.DB, `
		UPDATE chain_sync_checkpoints SET next_position = ?, observed_position = ? WHERE blockchain_id = ? AND stream = ?`,
		position+int64(required), position+int64(required)-1, lane.BlockchainID, lane.Stream)
	return transactionID
}

func drainSettlingLane(t *testing.T, lane SettlingPayoutLane) DrainResult {
	t.Helper()
	result, err := drainAsRuntime(t, lane.DB, lane.BlockchainID, lane.Stream)
	if err != nil || result.Disposition != DrainCaughtUp {
		t.Fatalf("drain = %+v, %v", result, err)
	}
	return result
}

func xrplSettlingLane(t *testing.T) SettlingPayoutLane {
	t.Helper()
	fixture := seedXRPLNetwork(t)
	return SettlingPayoutLane{
		DB: fixture.db, Stream: "live:xrpl:canonical:v1",
		BlockchainID: fixture.blockchainID, AssetID: fixture.assetID, WithdrawalID: fixture.withdrawalID,
		Treasury: xrplTreasuryAddress, Sender: xrplTreasuryAddress, AddressType: "xrpl_classic",
		Send: func(t *testing.T) (string, string, string) {
			t.Helper()
			execution, err := fixture.store.Claim(context.Background(), "xrpl-worker",
				[]uuid.UUID{fixture.blockchainID}, time.Minute)
			if err != nil || execution == nil {
				t.Fatalf("claim the XRPL withdrawal: %v", err)
			}
			prepared, err := fixture.store.PrepareSignedTransaction(context.Background(),
				execution.Lease, fixture.signer, xrplSigningRequest(7, 15))
			if err != nil {
				t.Fatalf("sign the XRPL withdrawal: %v", err)
			}
			if _, err := fixture.store.Broadcast(context.Background(), prepared, time.Second,
				func(context.Context, string) (xrploutbound.SendOutcome, string, error) {
					return xrploutbound.SendAccepted, "rippled-1", nil
				}); err != nil {
				t.Fatalf("broadcast the XRPL withdrawal: %v", err)
			}
			return prepared.TxHash, "0.000012", "12"
		},
		Record: func(t *testing.T, transactionID uuid.UUID) {
			testutil.RecordPayoutTransfer(t, fixture.db, transactionID)
		},
		Settle: func(t *testing.T) {
			t.Helper()
			if err := fixture.store.SettleNext(context.Background(), "xrpl-settler"); err != nil {
				t.Fatalf("settle the XRPL withdrawal: %v", err)
			}
		},
	}
}

func solanaSettlingLane(t *testing.T) SettlingPayoutLane {
	t.Helper()
	fixture := seedSolanaNetwork(t, false)
	return SettlingPayoutLane{
		DB: fixture.db, Stream: "live:solana:canonical:v1",
		BlockchainID: fixture.blockchainID, AssetID: fixture.assetID, WithdrawalID: fixture.withdrawalID,
		Treasury: solanaSourcePubkey, Sender: solanaSourcePubkey, AddressType: "solana_base58",
		Send: func(t *testing.T) (string, string, string) {
			t.Helper()
			execution, err := fixture.store.Claim(context.Background(), "solana-worker",
				[]uuid.UUID{fixture.blockchainID}, time.Minute)
			if err != nil || execution == nil {
				t.Fatalf("claim the Solana withdrawal: %v", err)
			}
			prepared, err := fixture.store.PrepareSignedTransaction(context.Background(),
				execution.Lease, fixture.signer, solanaSigningRequest(100_200, 100_300, 0))
			if err != nil {
				t.Fatalf("sign the Solana withdrawal: %v", err)
			}
			if _, err := fixture.store.Broadcast(context.Background(), prepared,
				func(context.Context, string) (solanaoutbound.SendOutcome, string, error) {
					return solanaoutbound.SendAccepted, "sig", nil
				}); err != nil {
				t.Fatalf("broadcast the Solana withdrawal: %v", err)
			}
			return prepared.TxHash, "0.000005", "5000"
		},
		Record: func(t *testing.T, transactionID uuid.UUID) {
			t.Helper()
			testutil.RecordPayoutTransfer(t, fixture.db, transactionID)
			// The signer's fee, its own event: settlement posts the fee only beside it.
			mustExec(t, fixture.db, `
				WITH fee AS (
				    INSERT INTO chain_events (
				        id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id, event_key, tx_id,
				        event_kind, source, status, finality, allowlist_revision, event_time)
				    SELECT gen_random_uuid(), blockchain_id, inclusion_block_id, inclusion_position, inclusion_block_hash,
				           id, 'solana:' || tx_hash || ':fee', tx_hash, 'solana_transaction_fee', 'node', 'canonical',
				           'provisional', 1, now()
				      FROM chain_transactions WHERE id = ?
				    RETURNING id, blockchain_id)
				INSERT INTO chain_effects (
				    id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind)
				SELECT gen_random_uuid(), fee.blockchain_id, fee.id, 'payer:' || ?, 0, ?, ?, -0.000005, '-5000', 'fee'
				  FROM fee`, transactionID, solanaSourcePubkey, fixture.nativeAssetID, solanaSourcePubkey)
		},
		Settle: func(t *testing.T) {
			t.Helper()
			if err := fixture.store.SettleNext(context.Background(), "solana-settler"); err != nil {
				t.Fatalf("settle the Solana withdrawal: %v", err)
			}
		},
	}
}

func TestAnXRPLOrSolanaPayoutIsAnnouncedOnceItSettles(t *testing.T) {
	t.Parallel()
	for _, family := range []struct {
		name string
		lane func(*testing.T) SettlingPayoutLane
	}{{"XRPL", xrplSettlingLane}, {"Solana", solanaSettlingLane}} {
		for _, customer := range []bool{true, false} {
			t.Run(family.name+map[bool]string{true: ", customer address", false: ", outside address"}[customer],
				func(t *testing.T) { AssertAPayoutIsAnnouncedOnceItSettles(t, family.lane(t), customer) })
		}
	}
}

func TestARevertedXRPLOrSolanaPayoutIsAnnouncedOnceItSettles(t *testing.T) {
	t.Parallel()
	for _, family := range []struct {
		name string
		lane func(*testing.T) SettlingPayoutLane
	}{{"XRPL", xrplSettlingLane}, {"Solana", solanaSettlingLane}} {
		for _, variant := range []struct {
			name                   string
			customer, confirmFirst bool
		}{
			{"customer address, reverted while detected", true, false},
			{"customer address, reverted once confirmed", true, true},
			{"outside address, reverted once confirmed", false, true},
		} {
			t.Run(family.name+", "+variant.name, func(t *testing.T) {
				AssertARevertedPayoutIsAnnouncedOnceItSettles(t, family.lane(t), variant.customer, variant.confirmFirst)
			})
		}
	}
}
