package evmoutbound

import (
	"errors"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Settlement takes a confirmed transaction first. One whose evidence it refuses is recorded and set aside,
// so the next candidate is reached: here a younger payout's detected transaction is linked.
func TestARefusedEVMSettlementDoesNotHoldBackTheNextCandidate(t *testing.T) {
	t.Parallel()
	fixture := seedCanonicalSettlementFixture(t, models.ChainTransactionStateConfirmed, true, true, true,
		"0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	db := fixture.broadcast.db
	refused := fixture.broadcast.prepared.WithdrawalID
	next, nextHash := uuid.New(), "0x"+strings.Repeat("d", 64)
	testutil.MustExec(t, db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, amount,
			destination_type, destination_address, fee_policy, status, tx_hash, broadcast_at,
			next_attempt_at, max_attempts, requested_by, created_at, updated_at, external_id
		) SELECT ?, blockchain_id, chain_asset_id, 2, 'address', destination_address,
		         'normal', 'broadcast', ?, now(), NULL, 10, 'evm-settlement-test', now(), now(), gen_random_uuid()::text
		    FROM withdrawals WHERE id = ?`, next, nextHash, refused)
	testutil.MustExec(t, db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash,
			state, effective_policy_id, effective_policy_version,
			required_confirmation_count, current_confirmation_count, remaining_confirmation_count,
			progress_percent, required_position, confirmation_calculated_at, scanner_stale,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, 'detected', ?, 1, 1, 0, 1, 0, ?, now(), false, now(), now())`,
		uuid.New(), fixture.transaction.BlockchainID, nextHash, fixture.block.ID, fixture.block.Position,
		*fixture.block.BlockHash, fixture.transaction.EffectivePolicyID, fixture.block.Position)

	var (
		passes  []error
		results []CanonicalSettlementResult
	)
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := NewStore(runtime)
		if err != nil {
			t.Fatal(err)
		}
		for pass := 0; pass < 2; pass++ {
			result, err := store.ProcessNextCanonicalWithdrawalForNetworks(
				t.Context(), "settlement-worker", []uuid.UUID{fixture.transaction.BlockchainID})
			passes, results = append(passes, err), append(results, result)
		}
	})
	if !errors.Is(passes[0], outbound.ErrSettlementRefused) ||
		!errors.Is(passes[0], ErrCanonicalSettlementConflict) ||
		!strings.Contains(passes[0].Error(), refused.String()) {
		t.Fatalf("the first pass = %v, want the wrong signer's payout refused", passes[0])
	}
	if passes[1] != nil || results[1].WithdrawalID != next || !results[1].Linked {
		t.Fatalf("the second pass = %+v, %v, want the younger payout linked", results[1], passes[1])
	}
	var state string
	if err := db.Raw(`
		SELECT string_agg(status || '/' || COALESCE(last_error, '-'), ',' ORDER BY id = ?)
		  FROM withdrawals WHERE id IN (?, ?)`, next, refused, next).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	if state != "broadcast/"+outbound.SettlementRefusedCode+",confirming/-" {
		t.Fatalf("refused,next = %s, want the refused one recorded and the next one linked", state)
	}
}
