package evmoutbound

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"fiatless/internal/applog"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The code a payout waits under while its treasury's pending nonce is one the gateway did not allocate.
const treasuryNonceDriftCode = "treasury_nonce_drift"

var ErrNonceDrift = errors.New("the EVM treasury's pending nonce is above the gateway's cursor and not proven spent")

// The account nonce a node answered at a canonical block below the followed reorg depth.
type AccountNonceAt struct {
	BlockID       uuid.UUID
	BlockPosition int64
	BlockHash     string
	ReorgDepth    uint64
	Nonce         uint64
}

// What the gate read for a network: the pending nonce to sign at, and the proof that adopts it above the cursor.
type treasuryNonce struct {
	pending uint64
	spent   *AccountNonceAt
}

type treasuryNonceState struct {
	BlockchainID  uuid.UUID  `gorm:"column:blockchain_id"`
	Treasury      string     `gorm:"column:treasury"`
	Cursor        string     `gorm:"column:cursor"`
	BlockID       *uuid.UUID `gorm:"column:block_id"`
	BlockPosition *int64     `gorm:"column:block_position"`
	BlockHash     *string    `gorm:"column:block_hash"`
}

// Each network's treasury, the gateway's next nonce for it (0 before its first), and the block a proof stands at.
func (s *Store) treasuryNonceStates(
	ctx context.Context, networkIDs []uuid.UUID, reorgDepth uint64,
) ([]treasuryNonceState, error) {
	var states []treasuryNonceState
	if err := s.db.WithContext(ctx).Raw(`
		SELECT network.id AS blockchain_id, lower(signer.main_address) AS treasury,
		       COALESCE(state.next_nonce, 0)::text AS cursor,
		       proof_block.id AS block_id, proof_block.position AS block_position, proof_block.block_hash
		  FROM blockchains AS network
		  JOIN chain_signer_bindings AS signer ON signer.blockchain_id = network.id
		  LEFT JOIN evm_account_nonce_states AS state
		    ON state.blockchain_id = network.id AND state.address = lower(signer.main_address)
		  LEFT JOIN chain_blocks AS proof_block
		    ON proof_block.blockchain_id = network.id AND proof_block.status = 'canonical'
		   AND proof_block.position = evm_nonce_proof_position(network.id, ?::bigint)
		 WHERE network.id IN ?
		 ORDER BY network.id`, int64(reorgDepth), networkIDs).Scan(&states).Error; err != nil {
		return nil, fmt.Errorf("read the EVM treasury nonce cursors: %w", err)
	}
	return states, nil
}

// Names the out-of-band nonce for the alert and every payout it holds back.
func (s *Store) recordNonceDrift(ctx context.Context, state treasuryNonceState, pending uint64) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`
			INSERT INTO evm_treasury_nonce_drifts (blockchain_id, address, pending_nonce, next_nonce)
			VALUES (?, ?, ?::numeric, ?::numeric)
			ON CONFLICT (blockchain_id, address) DO UPDATE
			   SET pending_nonce = EXCLUDED.pending_nonce, next_nonce = EXCLUDED.next_nonce,
			       observed_at = clock_timestamp()`,
			state.BlockchainID, state.Treasury, strconv.FormatUint(pending, 10), state.Cursor).Error; err != nil {
			return fmt.Errorf("record the EVM treasury nonce drift: %w", err)
		}
		if err := tx.Exec(`
			UPDATE withdrawals
			   SET last_error = ?, last_error_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE blockchain_id = ? AND status = 'queued' AND last_error IS DISTINCT FROM ?`,
			treasuryNonceDriftCode, state.BlockchainID, treasuryNonceDriftCode).Error; err != nil {
			return fmt.Errorf("record the EVM payouts the nonce drift holds back: %w", err)
		}
		return nil
	})
}

func (s *Store) clearNonceDrift(ctx context.Context, state treasuryNonceState) error {
	if err := s.db.WithContext(ctx).Exec(`
		DELETE FROM evm_treasury_nonce_drifts WHERE blockchain_id = ? AND address = ?`,
		state.BlockchainID, state.Treasury).Error; err != nil {
		return fmt.Errorf("clear the EVM treasury nonce drift: %w", err)
	}
	return nil
}

// Before the claim: a pending nonce above the cursor that no block below the followed reorg depth has spent holds the
// network back, since signing above it could leave a gap no lane fills. A network the node cannot answer for is
// left out of this tick, as an unread treasury is.
func (w *Worker) readTreasuryNonces(ctx context.Context, reading treasuryReading) (map[uuid.UUID]treasuryNonce, error) {
	networkIDs, _ := reading.ids()
	nonces := make(map[uuid.UUID]treasuryNonce, len(networkIDs))
	if len(networkIDs) == 0 {
		return nonces, nil
	}
	states, err := w.store.treasuryNonceStates(ctx, networkIDs, w.reorgDepth)
	if err != nil {
		for _, networkID := range networkIDs {
			reading.drop(networkID)
		}
		return nonces, err
	}
	var failed []error
	for _, state := range states {
		nonce, drifted, err := w.readTreasuryNonce(ctx, state)
		if err != nil || drifted {
			reading.drop(state.BlockchainID)
		}
		if err != nil {
			failed = append(failed, fmt.Errorf("read the EVM treasury nonce of %s: %w", state.BlockchainID, err))
			continue
		}
		if drifted {
			applog.L().Warn("an EVM treasury pending nonce the gateway did not allocate holds its payouts back",
				"blockchain_id", state.BlockchainID, "pending_nonce", nonce.pending, "next_nonce", state.Cursor)
			failed = append(failed, w.store.recordNonceDrift(ctx, state, nonce.pending))
			continue
		}
		nonces[state.BlockchainID] = nonce
		failed = append(failed, w.store.clearNonceDrift(ctx, state))
	}
	return nonces, errors.Join(failed...)
}

func (w *Worker) readTreasuryNonce(ctx context.Context, state treasuryNonceState) (treasuryNonce, bool, error) {
	network, ok := w.networks[state.BlockchainID]
	cursor, parseErr := strconv.ParseUint(state.Cursor, 10, 64)
	if !ok || parseErr != nil || !canonicalLowerAddress(state.Treasury) {
		return treasuryNonce{}, false, errors.New("invalid EVM treasury nonce state")
	}
	treasury := common.HexToAddress(state.Treasury)
	readContext, cancel := context.WithTimeout(ctx, w.observationTimeout)
	defer cancel()
	pending, err := network.Node.PendingNonceAt(readContext, treasury)
	if err != nil {
		return treasuryNonce{}, false, &nodeRequestError{"read the EVM treasury pending nonce", err}
	}
	nonce := treasuryNonce{pending: pending}
	if pending <= cursor {
		return nonce, false, nil
	}
	if state.BlockID == nil || state.BlockPosition == nil || state.BlockHash == nil ||
		!common.IsHexHash(*state.BlockHash) {
		return nonce, true, nil
	}
	spent, err := NonceAtCanonicalBlock(readContext, network.Node, treasury, common.HexToHash(*state.BlockHash))
	if err != nil {
		return treasuryNonce{}, false, &nodeRequestError{"read the EVM treasury nonce below the reorg depth", err}
	}
	if spent < pending {
		return nonce, true, nil
	}
	nonce.spent = &AccountNonceAt{
		BlockID: *state.BlockID, BlockPosition: *state.BlockPosition, BlockHash: strings.ToLower(*state.BlockHash),
		ReorgDepth: w.reorgDepth, Nonce: spent,
	}
	return nonce, false, nil
}
