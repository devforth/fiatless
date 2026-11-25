package evmsweep

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/outbound"
	"fiatless/internal/testutil"
	"fiatless/internal/tronoutbound"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// A TriggerConstantContract figure like a real TRC-20 transfer's, instead of the fixture's 1.
type constantEnergyNode struct {
	*tronLedgerNode
	energy int64
}

func (n *constantEnergyNode) EstimateEnergyAtHead(context.Context, string, string, []byte) (tronoutbound.Energy, error) {
	return tronoutbound.Energy{Used: n.energy}, nil
}

// Two confirmed legs on one network, the older first: a one-leg TRC-20 sweep, then another wallet's TRX sweep.
type landedSweeps struct {
	*tronTRC20SweepFixture
	tokenLeg, tokenHash, tokens string
	trxLeg, trxHash, swept      string
}

func newLandedSweeps(t *testing.T) landedSweeps {
	t.Helper()
	f := newTronTRC20SweepFixture(t)
	// The deposit wallet already holds the TRX its fee needs, so the plan is the token transfer alone.
	f.worker.planning.node = &constantEnergyNode{tronLedgerNode: f.node, energy: 65_000}
	f.creditDeposit(t, f.nativeAsset, "30")
	f.node.trx[f.deposit.Address()] = big.NewInt(30_000_000)
	ctx := context.Background()
	if err := f.worker.QueueSessions(ctx); err != nil {
		t.Fatalf("queue sessions: %v", err)
	}
	for planned := 0; planned < 2; planned++ {
		lease, err := f.store.ClaimPlanningForNetworks(ctx, "tron-planner", time.Minute, []uuid.UUID{f.blockchainID})
		if err != nil || lease == nil {
			t.Fatalf("claim planning round %d: lease=%v err=%v", planned, lease, err)
		}
		if _, err := f.store.AdvancePlanningPage(ctx, *lease, 50); err != nil {
			t.Fatalf("advance planning round %d: %v", planned, err)
		}
	}
	if err := f.worker.ReserveNext(ctx); err != nil {
		t.Fatalf("reserve the TRC-20 sweep: %v", err)
	}
	if got := f.scalar(t, `SELECT count(*) FROM evm_sweep_erc20_plan_legs WHERE blockchain_id = ?`,
		f.blockchainID); got != 1 {
		t.Fatalf("the plan has %d legs, want the token transfer alone", got)
	}
	s := landedSweeps{tronTRC20SweepFixture: f}
	s.tokenHash = f.broadcastNext(t, "token_transfer")
	s.tokenLeg = f.text(t, `SELECT id::text FROM evm_sweep_leg_executions
		WHERE blockchain_id = ? AND kind = 'token_transfer'`, f.blockchainID)
	s.tokens = decimal.RequireFromString(f.text(t,
		`SELECT (token_amount_atomic / 1000000)::text FROM evm_sweep_erc20_plans WHERE blockchain_id = ?`,
		f.blockchainID)).String()
	f.advanceHead(t)
	f.confirm(t, s.tokenHash, f.deposit.Address(), f.depositRowID, 27_300_000)
	f.principalLands(t, s.tokenHash, f.deposit.Address(), f.treasury.Address(), s.tokens, f.tokenAsset)

	second, secondRow := s.secondTRXDeposit(t)
	if err := f.worker.QueueSessions(ctx); err != nil {
		t.Fatalf("queue the second wallet's session: %v", err)
	}
	lease, err := f.store.ClaimPlanningForNetworks(ctx, "tron-planner-2", time.Minute, []uuid.UUID{f.blockchainID})
	if err != nil || lease == nil {
		t.Fatalf("claim the TRX planning: lease=%v err=%v", lease, err)
	}
	if _, err := f.store.AdvancePlanningPage(ctx, *lease, 50); err != nil {
		t.Fatalf("plan the TRX session: %v", err)
	}
	if err := f.worker.ReserveNext(ctx); err != nil {
		t.Fatalf("reserve the second wallet's TRX: %v", err)
	}
	s.trxHash = f.broadcastNext(t, "native_transfer")
	s.trxLeg = f.text(t, `SELECT id::text FROM evm_sweep_leg_executions
		WHERE blockchain_id = ? AND kind = 'native_transfer'`, f.blockchainID)
	s.swept = decimal.RequireFromString(f.text(t, `
		SELECT (plan.amount_atomic / 1000000)::text
		  FROM evm_sweep_leg_executions AS execution
		  JOIN evm_sweep_native_plans AS plan ON plan.id = execution.native_plan_id
		 WHERE execution.id = ?`, s.trxLeg)).String()
	f.confirm(t, s.trxHash, second.Address(), secondRow, 265_000)
	f.principalLands(t, s.trxHash, second.Address(), f.treasury.Address(), s.swept, f.nativeAsset)
	return s
}

// A second deposit wallet that asked for TRX and holds 5 TRX, confirmed, on the node and in the effects.
func (s landedSweeps) secondTRXDeposit(t *testing.T) (*tronSweepKey, uuid.UUID) {
	t.Helper()
	key := newTronSweepKey(t)
	walletRow, depositID := uuid.New(), uuid.New()
	testutil.MustExec(t, s.db, `
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, 2, 'm/44''/195''/0''/0/2', now(), now())`, walletRow, key.Address(), s.metaID)
	testutil.MustExec(t, s.db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, requested_address_type, actual_address_type, address, status,
			history_sync_status, history_sync_completed_at, max_attempts, next_attempt_at, requested_by,
			completed_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, 'tron_base58check', 'tron_base58check', ?, 'active', 'completed',
			now() - interval '2 minutes', 10, NULL, ?, now() - interval '2 minutes',
			now() - interval '3 minutes', now() - interval '2 minutes')`,
		depositID, s.blockchainID, walletRow, "tron-sweep-second-"+s.suffix, key.Address(), s.seed.owner)
	testutil.MustExec(t, s.db, `
		INSERT INTO deposit_wallet_requested_assets (
			deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision, created_at
		) VALUES (?, ?, ?, 1, now() - interval '3 minutes')`, depositID, s.blockchainID, s.nativeAsset)
	var block struct {
		Position int64  `gorm:"column:position"`
		Hash     string `gorm:"column:block_hash"`
	}
	if err := s.db.Raw(`SELECT position, block_hash FROM chain_blocks WHERE id = ?`, s.blockID).Scan(&block).Error; err != nil {
		t.Fatal(err)
	}
	txID, eventID := uuid.New(), uuid.New()
	txHash := strings.Repeat("cafe0001", 8)
	testutil.MustExec(t, s.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state,
			effective_policy_id, effective_policy_version, confirmation_mode, required_confirmation_count,
			current_confirmation_count, remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, 'confirmed', ?, 1, 'count', 1, 1, 0, 100, now(), now(), false, now(), now())`,
		txID, s.blockchainID, txHash, s.blockID, block.Position, block.Hash, s.policyID)
	testutil.MustExec(t, s.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, event_key, tx_id, event_kind, source, status,
			finality, allowlist_revision, event_time, created_at, updated_at, chain_transaction_id
		) VALUES (?, ?, ?, ?, ?, 'tron-second-credit', ?, 'transfer', 'node', 'canonical', 'finalized', 1,
			now(), now(), now(), ?)`, eventID, s.blockchainID, s.blockID, block.Position, block.Hash, txHash, txID)
	testutil.MustExec(t, s.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, wallet_id, address, amount,
			raw_amount, kind, created_at
		) VALUES (?, ?, ?, 'tron-second-credit-effect', 0, ?, ?, ?, 5, '5', 'balance_delta', now())`,
		uuid.New(), s.blockchainID, eventID, s.nativeAsset, walletRow, key.Address())
	s.node.trx[key.Address()] = big.NewInt(5_000_000)
	s.executions.tronResolver.(tronSweepKeyring)[key.Address()] = key
	return key, walletRow
}

const injectedSweepRefusal = "the ledger refuses this sweep leg"

// Refuses every row that table gets for the leg, before it is written.
func (s landedSweeps) refuse(t *testing.T, table, leg string) {
	t.Helper()
	testutil.MustExec(t, s.db, `
		CREATE FUNCTION test_refuse_sweep_leg() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF NEW.evm_sweep_leg_execution_id = '`+leg+`'::uuid THEN
				RAISE EXCEPTION '`+injectedSweepRefusal+`' USING ERRCODE = '23514';
			END IF;
			RETURN NEW;
		END $$`)
	testutil.MustExec(t, s.db, `
		CREATE TRIGGER test_refuse_sweep_leg BEFORE INSERT ON `+table+`
		FOR EACH ROW EXECUTE FUNCTION test_refuse_sweep_leg()`)
}

// The swept principal the ledger posted for txHash, both sides.
func (s landedSweeps) principal(t *testing.T, txHash string) string {
	t.Helper()
	return s.text(t, `
		SELECT COALESCE(string_agg(effect.effect_key || ' ' || posting.direction || ' ' ||
		                           trim_scale(posting.amount)::text, ', ' ORDER BY effect.effect_index), '')
		  FROM project_asset_postings AS posting
		  JOIN chain_effects AS effect ON effect.id = posting.chain_effect_id
		  JOIN chain_events AS event ON event.id = effect.event_id
		  JOIN chain_transactions AS transaction ON transaction.id = event.chain_transaction_id
		 WHERE transaction.tx_hash = ? AND effect.kind = 'balance_delta'`, txHash)
}

// Settlement takes the older leg first. A leg refused at any step is recorded and set aside, so the next one
// links, posts and settles; one refused only at its fee keeps its link, so its principal posts on both sides.
func TestARefusedSweepLegDoesNotHoldBackTheNext(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		refused    string
		tokenLeg   string
		tokenPosts func(landedSweeps) string
	}{
		{refused: "nothing", tokenLeg: "settled/false/1/consumed",
			tokenPosts: func(s landedSweeps) string { return "from debit " + s.tokens + ", to credit " + s.tokens }},
		{refused: "evm_sweep_fee_settlements", tokenLeg: "broadcast/true/1/active",
			tokenPosts: func(s landedSweeps) string { return "from debit " + s.tokens + ", to credit " + s.tokens }},
		{refused: "evm_sweep_transaction_links", tokenLeg: "broadcast/true/0/active",
			tokenPosts: func(landedSweeps) string { return "" }},
	} {
		t.Run("refused="+test.refused, func(t *testing.T) {
			s := newLandedSweeps(t)
			if test.refused != "nothing" {
				s.refuse(t, test.refused, s.tokenLeg)
			}
			var (
				passes  []error
				results []SweepSettlementResult
			)
			testutil.WithPostgresRole(t, s.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				schemaOwner := s.executions.db
				s.executions.db = runtime
				defer func() { s.executions.db = schemaOwner }()
				for pass := 0; pass < 2; pass++ {
					result, err := s.executions.SettleNextCanonicalSweep(context.Background(), tronSweepFixtureOwner,
						[]uuid.UUID{s.blockchainID})
					passes, results = append(passes, err), append(results, result)
				}
			})
			if test.refused == "nothing" {
				if passes[0] != nil || results[0].ExecutionID.String() != s.tokenLeg || !results[0].Settled {
					t.Fatalf("the first pass = %+v, %v, want the token leg settled", results[0], passes[0])
				}
			} else if !errors.Is(passes[0], outbound.ErrSettlementRefused) ||
				!strings.Contains(passes[0].Error(), s.tokenLeg) {
				t.Fatalf("the first pass = %v, want the token leg refused", passes[0])
			}
			if passes[1] != nil || results[1].ExecutionID.String() != s.trxLeg || !results[1].Linked ||
				!results[1].Settled {
				t.Fatalf("the second pass = %+v, %v, want the TRX leg linked and settled", results[1], passes[1])
			}
			s.drainConfirmations(t)

			if got, want := s.principal(t, s.tokenHash), test.tokenPosts(s); got != want {
				t.Fatalf("the token leg's principal posted %q, want %q", got, want)
			}
			if got, want := s.principal(t, s.trxHash), "from debit "+s.swept+", to credit "+s.swept; got != want {
				t.Fatalf("the next leg's principal posted %q, want %q", got, want)
			}
			legs := s.text(t, `
				SELECT string_agg(execution.status || '/' ||
				                  (execution.metadata ->> 'settlement_refused_at' IS NOT NULL)::text || '/' ||
				                  (SELECT count(*) FROM evm_sweep_transaction_links AS link
				                    WHERE link.evm_sweep_leg_execution_id = execution.id)::text || '/' ||
				                  (SELECT reservation.status FROM evm_sweep_fee_reservations AS reservation
				                    WHERE reservation.id = execution.fee_reservation_id),
				                  ',' ORDER BY execution.created_at)
				  FROM evm_sweep_leg_executions AS execution WHERE execution.blockchain_id = ?`, s.blockchainID)
			if want := test.tokenLeg + ",settled/false/1/consumed"; legs != want {
				t.Fatalf("token,trx legs = %s, want %s", legs, want)
			}
		})
	}
}
