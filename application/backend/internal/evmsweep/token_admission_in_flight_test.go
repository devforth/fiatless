package evmsweep

import (
	"context"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/assets"
	"fiatless/internal/chainsync/provisioning"
	tronruntimeassets "fiatless/internal/chainsync/tron/runtimeassets"
	"fiatless/internal/ledger"
	"fiatless/internal/testutil"
	tronaddress "fiatless/pkg/blockchains/tron/address"

	"github.com/google/uuid"
)

// Listing a token publishes revision 2 and moves the checkpoint and every asset state to it in one transaction.
func (f *tronTRC20SweepFixture) admitAnotherToken(t *testing.T) {
	t.Helper()
	raw := make([]byte, 21)
	raw[0] = 0x41
	for index := 1; index < len(raw); index++ {
		raw[index] = 0x55
	}
	contract, err := tronaddress.NewTronAddressFromBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	token, err := assets.NewTronTRC20(contract.String())
	if err != nil {
		t.Fatal(err)
	}
	admitted, err := provisioning.AdmitCanonicalAsset(context.Background(), f.db, provisioning.AdmitAsset{
		BlockchainID: f.blockchainID, Asset: token, AmountModel: ledger.AmountModelAtomicInteger,
		Decimals: 6, CoinID: f.coinID, Owner: "token-admission-test",
	}, tronruntimeassets.Binding())
	if err != nil {
		t.Fatalf("admit a token: %v", err)
	}
	if admitted.Revision != 2 || admitted.Adoption.CheckpointsMoved != 1 {
		t.Fatalf("admitted revision %d moving %d checkpoints, want revision 2 adopted by the checkpoint",
			admitted.Revision, admitted.Adoption.CheckpointsMoved)
	}
}

// Another customer's wallet holding 5 TRX on the ledger and the node, opened after the admission.
func (f *tronTRC20SweepFixture) addTRXDeposit(t *testing.T) string {
	t.Helper()
	key := newTronSweepKey(t)
	walletRow, depositID, txID, eventID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, 2, 'm/44''/195''/0''/0/2', now(), now())`, walletRow, key.Address(), f.metaID)
	testutil.MustExec(t, f.db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id,
			requested_address_type, actual_address_type, address, status,
			history_sync_status, history_sync_completed_at, max_attempts,
			next_attempt_at, requested_by, completed_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?,
			'active', 'completed', now() - interval '2 minutes', 10, NULL, ?,
			now() - interval '2 minutes', now() - interval '3 minutes',
			now() - interval '2 minutes')`,
		depositID, f.blockchainID, walletRow, "tron-sweep-second-"+f.suffix,
		f.seed.addressType, f.seed.addressType, key.Address(), f.seed.owner)
	testutil.MustExec(t, f.db, `
		INSERT INTO deposit_wallet_requested_assets (
			deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision, created_at
		) VALUES (?, ?, ?, (SELECT allowlist_revision FROM chain_asset_states WHERE chain_asset_id = ?),
			now() - interval '3 minutes')`, depositID, f.blockchainID, f.nativeAsset, f.nativeAsset)
	var block struct {
		Position int64  `gorm:"column:position"`
		Hash     string `gorm:"column:block_hash"`
	}
	if err := f.db.Raw(`SELECT position, block_hash FROM chain_blocks WHERE id = ?`, f.blockID).
		Scan(&block).Error; err != nil {
		t.Fatal(err)
	}
	txHash := strings.Repeat("5e", 32)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, effective_policy_id, effective_policy_version,
			confirmation_mode, required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, 'confirmed', ?, 1, 'count', 1, 1, 0, 100,
			now(), now(), false, now(), now())`,
		txID, f.blockchainID, txHash, f.blockID, block.Position, block.Hash, f.policyID)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, event_key,
			tx_id, event_kind, source, status, finality, allowlist_revision,
			event_time, created_at, updated_at, chain_transaction_id
		) VALUES (?, ?, ?, ?, ?, 'tron-credit-second', ?, 'transfer', 'node', 'canonical',
			'finalized', 1, now(), now(), now(), ?)`,
		eventID, f.blockchainID, f.blockID, block.Position, block.Hash, txHash, txID)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			wallet_id, address, amount, raw_amount, kind, created_at
		) VALUES (?, ?, ?, 'tron-credit-second-effect', 0, ?, ?, ?, 5, '5', 'balance_delta', now())`,
		uuid.New(), f.blockchainID, eventID, f.nativeAsset, walletRow, key.Address())
	f.node.trx[key.Address()] = big.NewInt(5_000_000)
	f.executions.tronResolver.(tronSweepKeyring)[key.Address()] = key
	return key.Address()
}

func (f *tronTRC20SweepFixture) runLane(t *testing.T, ticks int) {
	t.Helper()
	ctx := context.Background()
	for tick := 0; tick < ticks; tick++ {
		for _, step := range []func(context.Context) error{
			f.worker.ProcessNext, f.worker.ReleaseUnpreparableSweeps, f.worker.TerminaliseExpired,
			f.worker.RecoverExpired, f.worker.QueueSessions, f.worker.PlanNext, f.worker.ReserveNext,
		} {
			if err := step(ctx); err != nil {
				t.Fatalf("tick %d: %v", tick, err)
			}
		}
	}
}

// Revisions only add assets: a sweep reserved under the old one still signs, and the network's queue moves on.
func TestAReservedSweepOutlivesATokenAdmission(t *testing.T) {
	t.Parallel()
	for _, admit := range []bool{false, true} {
		name := "no admission"
		if admit {
			name = "admission"
		}
		t.Run(name, func(t *testing.T) {
			f := newTronTRC20SweepFixture(t)
			f.reserve(t)
			gasHash := f.broadcastNext(t, "gas_top_up")
			f.topUpLands(t, gasHash)
			if result := f.settle(t); !result.Settled || result.ItemSettled {
				t.Fatalf("the top-up settled as %+v", result)
			}
			if admit {
				f.admitAnotherToken(t)
			}
			second := f.addTRXDeposit(t)
			f.asRuntime(t, func() { f.runLane(t, 4) })

			if got := f.signedIntents(t, "token_transfer"); got != 1 {
				t.Fatalf("%d token legs signed, want the one reserved under revision 1", got)
			}
			if got := f.scalar(t, `
				SELECT count(*) FROM evm_sweep_signed_transaction_intents AS intent
				  JOIN evm_sweep_leg_executions AS execution ON execution.id = intent.evm_sweep_leg_execution_id
				 WHERE execution.source_address = ?`, second); got != 1 {
				t.Fatalf("the other wallet's TRX sweep signed %d legs, want 1", got)
			}
		})
	}
}

// A session queued before the admission plans and reserves under its own revision; nothing fails it as drift.
func TestASessionQueuedBeforeATokenAdmissionStillPlans(t *testing.T) {
	t.Parallel()
	f := newTronTRC20SweepFixture(t)
	ctx := context.Background()
	if err := f.worker.QueueSessions(ctx); err != nil {
		t.Fatal(err)
	}
	session := f.text(t, `
		SELECT id::text FROM evm_sweep_sessions WHERE blockchain_id = ? AND chain_asset_id = ? AND status = 'queued'`,
		f.blockchainID, f.tokenAsset)
	f.admitAnotherToken(t)

	f.asRuntime(t, func() {
		for _, step := range []func(context.Context) error{f.worker.PlanNext, f.worker.PlanNext, f.worker.ReserveNext} {
			if err := step(ctx); err != nil {
				t.Fatal(err)
			}
		}
	})
	if got := f.text(t, `
		SELECT session.status || '/' || session.allowlist_revision || '/' || COALESCE(string_agg(item.status, ','), '')
		  FROM evm_sweep_sessions AS session
		  LEFT JOIN evm_sweep_items AS item ON item.session_id = session.id
		 WHERE session.id = ? GROUP BY session.id`, session); got != "planned/1/reserved" {
		t.Fatalf("the token session queued before the admission is %q, want planned/1/reserved", got)
	}
}

// An admitted revision is not drift, so it must not stand in front of a session that did drift.
func TestAnAdmissionDoesNotHideADriftedSession(t *testing.T) {
	t.Parallel()
	f := newTronTRC20SweepFixture(t)
	ctx := context.Background()
	queued := map[string]string{}
	for _, asset := range []struct {
		name string
		id   uuid.UUID
	}{{"native", f.nativeAsset}, {"token", f.tokenAsset}} {
		session, err := f.store.QueueSession(ctx, QueueSessionRequest{
			BlockchainID: f.blockchainID, ChainAssetID: asset.id, RequestToken: uuid.New(), CreatedBy: "drift-test",
		})
		if err != nil {
			t.Fatalf("queue the %s session: %v", asset.name, err)
		}
		queued[asset.name] = session.ID.String()
	}
	f.admitAnotherToken(t)
	testutil.MustExec(t, f.db, `
		UPDATE chain_asset_states SET sweep_enabled = false, updated_at = clock_timestamp()
		 WHERE chain_asset_id = ?`, f.tokenAsset)

	var lease *PlanningLease
	f.asRuntime(t, func() {
		var err error
		lease, err = f.store.ClaimPlanningForNetworks(ctx, "drift-planner", time.Minute, []uuid.UUID{f.blockchainID})
		if err != nil {
			t.Fatalf("claim planning: %v", err)
		}
	})
	if lease.SessionID.String() != queued["native"] {
		t.Fatalf("claimed session %s, want the native one %s", lease.SessionID, queued["native"])
	}
	if got := f.text(t, `SELECT status || '/' || COALESCE(failure_code, '') FROM evm_sweep_sessions WHERE id = ?`,
		queued["token"]); got != "failed/"+planningPolicyDriftCode {
		t.Fatalf("the session whose asset lost its sweep capability is %s after the pass, want failed/%s",
			got, planningPolicyDriftCode)
	}
}
