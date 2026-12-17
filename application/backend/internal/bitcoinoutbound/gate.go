package bitcoinoutbound

import (
	"context"
	"fmt"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/bitcoinutxo"
	"github.com/devforth/fiatless/application/backend/internal/blockchains/bitcoin/txsize"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/google/uuid"
)

// Overhead and the widest output an accepted destination pays to (P2WSH and taproot, 43 vbytes).
var fixedVBytes = int64(txsize.TransactionVBytes(nil, [][]byte{append([]byte{0x51, 0x20}, make([]byte, 32)...)}))

// bitcoinutxo's inputs cap: a payout that needs more cannot be selected at all.
const maxSelectedInputs = 200

// Prices the treasury's coins at this cycle's fee rate.
type feeGate struct {
	rate        int64
	inputVBytes int64
}

// A never-signed payout the ledger covers but the coins, largest first as selection takes them, cannot with its fee.
// The most each treasury pays (its best prefix of at most maxSelectedInputs coins, less that prefix's fee) is read
// once per statement: correlated, it read every treasury coin once per held payout.
func (g feeGate) heldBack() string {
	return fmt.Sprintf(`(
	NOT EXISTS (
	    SELECT 1 FROM bitcoin_transaction_intents AS signed
	     WHERE signed.withdrawal_id = candidate.id
	       AND signed.blockchain_id = candidate.blockchain_id)
	AND candidate.amount * 100000000 > COALESCE(((
	    SELECT jsonb_object_agg(funding.blockchain_id::text, funding.most)
	      FROM (SELECT custody.blockchain_id, max(prefix.funded - %d * (%d + prefix.inputs * %d)) AS most
	              FROM chain_signer_bindings AS custody
	             CROSS JOIN LATERAL (
	                   SELECT sum(top.amount_sat) OVER taken AS funded, row_number() OVER taken AS inputs
	                     FROM (SELECT coin.amount_sat, coin.id
	                             FROM bitcoin_utxos AS coin
	                             -- Fenced, by key alone, as bitcoinutxo's selection reads a coin's creator.
	                             CROSS JOIN LATERAL (
	                                 SELECT creator.blockchain_id, creator.state FROM chain_transactions AS creator
	                                  WHERE creator.id = coin.chain_transaction_id
	                                 OFFSET 0) AS creator
	                            WHERE coin.blockchain_id = custody.blockchain_id
	                              AND coin.address = custody.main_address
	                              AND creator.blockchain_id = coin.blockchain_id AND creator.state <> 'reverted'
	                              AND coin.status = 'available' AND %s
	                            ORDER BY coin.amount_sat DESC, coin.id
	                            LIMIT %d) AS top
	                   WINDOW taken AS (ORDER BY top.amount_sat DESC, top.id)) AS prefix
	             GROUP BY custody.blockchain_id) AS funding) ->> candidate.blockchain_id::text)::numeric, -1)
	AND %s)`, g.rate, fixedVBytes, g.inputVBytes, bitcoinutxo.MatureCoin, maxSelectedInputs,
		outbound.LedgerCovers(nil))
}

// A gate, not a spend: the claim spends an attempt, so a payout the treasury cannot fund must wait unclaimed.
func (s *Store) claimFundable(
	ctx context.Context, owner string, networkIDs []uuid.UUID, leaseDuration time.Duration, gate feeGate,
) (*Execution, error) {
	if gate.rate <= 0 || gate.inputVBytes <= 0 {
		return nil, ErrInvalidStore
	}
	return s.claim(ctx, owner, networkIDs, leaseDuration, parkedCandidateFilter+`
			          AND NOT `+gate.heldBack())
}

// Names why a payout waits: an unclaimed row records nothing on its own.
func (s *Store) markHeldBack(ctx context.Context, networkIDs []uuid.UUID, gate feeGate) error {
	if err := s.db.WithContext(ctx).Exec(`
		UPDATE withdrawals AS candidate
		   SET last_error = ?, last_error_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE candidate.blockchain_id IN ? AND candidate.status = 'queued'
		   AND candidate.last_error IS DISTINCT FROM ?
		   AND `+gate.heldBack(),
		string(CodeTreasuryFundsInsufficient), networkIDs, string(CodeTreasuryFundsInsufficient)).Error; err != nil {
		return fmt.Errorf("record the Bitcoin payouts waiting on the treasury: %w", err)
	}
	return nil
}

// The node prices payouts above the ceiling: each queued one that names no other reason names it until fees fall, and
// over false clears that name alone, so a payout waiting on the treasury or a scheduled retry keeps its own.
func (s *Store) markOverTheFeeLimit(ctx context.Context, networkIDs []uuid.UUID, over bool) error {
	query := `
		UPDATE withdrawals
		   SET last_error = NULL, last_error_at = NULL, updated_at = clock_timestamp()
		 WHERE blockchain_id IN ? AND status = 'queued' AND last_error = ?`
	arguments := []any{networkIDs, outbound.FeeAboveLimitCode}
	if over {
		query = `
		UPDATE withdrawals
		   SET last_error = ?, last_error_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE blockchain_id IN ? AND status = 'queued' AND last_error IS NULL`
		arguments = []any{outbound.FeeAboveLimitCode, networkIDs}
	}
	if err := s.db.WithContext(ctx).Exec(query, arguments...).Error; err != nil {
		return fmt.Errorf("record the Bitcoin payouts waiting for the network fee to fall: %w", err)
	}
	return nil
}

// Queued work that is due, or a signing whose lease lapsed, which the claim requeues first.
func (s *Store) hasDueWork(ctx context.Context, networkIDs []uuid.UUID) (bool, error) {
	var due bool
	if err := s.db.WithContext(ctx).Raw(`
		SELECT EXISTS (
		    SELECT 1 FROM withdrawals
		     WHERE blockchain_id IN ?
		       AND ((status = 'queued'
		             AND (next_attempt_at IS NULL OR next_attempt_at <= clock_timestamp())
		             AND attempt_count < max_attempts)
		         OR (status = 'signing' AND lease_expires_at <= clock_timestamp())))
	`, networkIDs).Row().Scan(&due); err != nil {
		return false, fmt.Errorf("look for due Bitcoin withdrawal work: %w", err)
	}
	return due, nil
}

func (s *Store) FailUnsignedClaim(ctx context.Context, lease Lease, code, message string) error {
	if s == nil || s.lane == nil {
		return ErrInvalidStore
	}
	return s.lane.FailUnsignedClaim(ctx, lease, code, message)
}

// The gate prices coins at this cycle's rate; the ceiling rate bounds every cycle's.
func (w *Worker) PayoutCeilings() map[uuid.UUID]treasurycustody.PayoutCeiling {
	if w == nil {
		return nil
	}
	// NewPolicyFeeSource refuses a ceiling below the 1 sat/vB floor.
	source, ok := w.fees.(*PolicyFeeSource)
	if !ok || source == nil {
		return nil
	}
	ceiling := treasurycustody.PayoutCeiling{
		SatPerVByte: source.policy.MaximumSatPerVByte, FixedVBytes: fixedVBytes,
		InputVBytes: w.inputVBytes, MaxInputs: maxSelectedInputs,
		ChangeVBytes: w.changeVBytes, ChangeDust: w.changeDust,
	}
	ceilings := make(map[uuid.UUID]treasurycustody.PayoutCeiling, len(w.config.NetworkIDs))
	for _, networkID := range w.config.NetworkIDs {
		ceilings[networkID] = ceiling
	}
	return ceilings
}
