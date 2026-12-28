package evmoutbound

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The code a payout waits under while its treasury's pending nonce is one the gateway did not allocate.
const treasuryNonceDriftCode = "treasury_nonce_drift"

var ErrNonceDrift = errors.New("the EVM treasury's pending nonce is above the gateway's cursor and not proven spent")

var errNoConfirmedBlock = errors.New("the scanner holds no canonical block at the confirmed position yet")

// The account nonce a node answered at a block the chain had confirmed; it counts once that block has sunk below the
// followed reorg depth while still canonical.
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
	// The confirmed block showed the cursor's nonce free, not the fail-open path.
	checked bool
}

type treasuryNonceState struct {
	BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
	Treasury     string    `gorm:"column:treasury"`
	Cursor       string    `gorm:"column:cursor"`
	// The confirmed block, where a full node still keeps the account's state.
	BlockID       *uuid.UUID `gorm:"column:block_id"`
	BlockPosition *int64     `gorm:"column:block_position"`
	BlockHash     *string    `gorm:"column:block_hash"`
	// The newest block below the followed reorg depth, where only a node with deeper state answers.
	SunkID       *uuid.UUID `gorm:"column:sunk_id"`
	SunkPosition *int64     `gorm:"column:sunk_position"`
	SunkHash     *string    `gorm:"column:sunk_hash"`
	// A sweep's deposit address, read in Treasury's place: it signs only once the confirmed block shows its next nonce
	// free, never on the treasury's fail-open path.
	Deposit bool `gorm:"-"`
}

// Each network's treasury, the gateway's next nonce for it (0 before its first), and its confirmed and sunk blocks.
func (s *Store) treasuryNonceStates(
	ctx context.Context, networkIDs []uuid.UUID, reorgDepth uint64,
) ([]treasuryNonceState, error) {
	var states []treasuryNonceState
	if err := s.db.WithContext(ctx).Raw(`
		SELECT network.id AS blockchain_id, lower(signer.main_address) AS treasury,
		       COALESCE(state.next_nonce, 0)::text AS cursor,
		       confirmed.id AS block_id, confirmed.position AS block_position, confirmed.block_hash,
		       sunk.id AS sunk_id, sunk.position AS sunk_position, sunk.block_hash AS sunk_hash
		  FROM blockchains AS network
		  JOIN chain_signer_bindings AS signer ON signer.blockchain_id = network.id
		  LEFT JOIN evm_account_nonce_states AS state
		    ON state.blockchain_id = network.id AND state.address = lower(signer.main_address)
		  LEFT JOIN chain_blocks AS confirmed
		    ON confirmed.blockchain_id = network.id AND confirmed.status = 'canonical'
		   AND confirmed.position = evm_confirmed_position(network.id)
		  LEFT JOIN chain_blocks AS sunk
		    ON sunk.blockchain_id = network.id AND sunk.status = 'canonical'
		   AND sunk.position = evm_nonce_proof_position(network.id, ?::bigint)
		 WHERE network.id IN ?
		 ORDER BY network.id`, int64(reorgDepth), networkIDs).Scan(&states).Error; err != nil { //nolint:gosec // G115: NewWorkerWithConfig held it to MaxInt64
		return nil, fmt.Errorf("read the EVM treasury nonce cursors: %w", err)
	}
	return states, nil
}

// The highest recorded answer at a block still canonical, at or below position, that reaches pending, the deepest of
// equal ones, and whether that block has sunk below the followed reorg depth. Nonces only grow, so an answer stays
// true while its block sinks.
func RecordedNonceProof(
	db *gorm.DB, blockchainID uuid.UUID, address string, pending, reorgDepth uint64, position int64,
) (*AccountNonceAt, bool, error) {
	var recorded []struct {
		BlockID       uuid.UUID `gorm:"column:block_id"`
		BlockPosition int64     `gorm:"column:block_position"`
		BlockHash     string    `gorm:"column:block_hash"`
		AccountNonce  string    `gorm:"column:account_nonce"`
		Sunk          bool      `gorm:"column:sunk"`
	}
	if err := db.Raw(`
		SELECT proof.block_id, proof.block_position, proof.block_hash, proof.account_nonce::text AS account_nonce,
		       COALESCE(proof.block_position <= evm_nonce_proof_position(proof.blockchain_id, ?::bigint), FALSE) AS sunk
		  FROM evm_nonce_consumption_proofs AS proof
		  JOIN chain_blocks AS block
		    ON block.id = proof.block_id AND block.blockchain_id = proof.blockchain_id
		   AND block.position = proof.block_position AND block.block_hash = proof.block_hash
		   AND block.status = 'canonical'
		 WHERE proof.blockchain_id = ? AND proof.address = ? AND proof.account_nonce >= ?::numeric
		   AND proof.followed_reorg_depth > 0 AND proof.block_position <= ?
		   AND proof.retired_at IS NULL
		 ORDER BY proof.account_nonce DESC, proof.block_position
		 LIMIT 1`, int64(reorgDepth), blockchainID, strings.ToLower(address), strconv.FormatUint(pending, 10), //nolint:gosec // G115: NewWorkerWithConfig held it to MaxInt64
		position).Scan(&recorded).Error; err != nil {
		return nil, false, fmt.Errorf("read the recorded EVM treasury nonce: %w", err)
	}
	if len(recorded) == 0 {
		return nil, false, nil
	}
	nonce, err := strconv.ParseUint(recorded[0].AccountNonce, 10, 64)
	if err != nil {
		return nil, false, errors.New("invalid recorded EVM treasury nonce")
	}
	return &AccountNonceAt{
		BlockID: recorded[0].BlockID, BlockPosition: recorded[0].BlockPosition, BlockHash: recorded[0].BlockHash,
		ReorgDepth: reorgDepth, Nonce: nonce,
	}, recorded[0].Sunk, nil
}

// The highest answer kept at a canonical block showing the account past nonce, count-only ones too: it only holds.
func KeptAnswerPast(db *gorm.DB, blockchainID uuid.UUID, address string, nonce uint64) (*AccountNonceAt, error) {
	var kept []struct {
		BlockID       uuid.UUID `gorm:"column:block_id"`
		BlockPosition int64     `gorm:"column:block_position"`
		BlockHash     string    `gorm:"column:block_hash"`
		AccountNonce  string    `gorm:"column:account_nonce"`
	}
	if err := db.Raw(`
		SELECT proof.block_id, proof.block_position, proof.block_hash, proof.account_nonce::text AS account_nonce
		  FROM evm_nonce_consumption_proofs AS proof
		  JOIN chain_blocks AS block
		    ON block.id = proof.block_id AND block.blockchain_id = proof.blockchain_id
		   AND block.position = proof.block_position AND block.block_hash = proof.block_hash
		   AND block.status = 'canonical'
		 WHERE proof.blockchain_id = ? AND proof.address = ? AND proof.account_nonce > ?::numeric
		   AND proof.retired_at IS NULL
		 ORDER BY proof.account_nonce DESC, proof.block_position
		 LIMIT 1`, blockchainID, strings.ToLower(address), strconv.FormatUint(nonce, 10)).Scan(&kept).Error; err != nil {
		return nil, fmt.Errorf("read the kept EVM nonce answers: %w", err)
	}
	if len(kept) == 0 {
		return nil, nil
	}
	account, err := strconv.ParseUint(kept[0].AccountNonce, 10, 64)
	if err != nil {
		return nil, errors.New("invalid kept EVM nonce answer")
	}
	return &AccountNonceAt{BlockID: kept[0].BlockID, BlockPosition: kept[0].BlockPosition, BlockHash: kept[0].BlockHash,
		Nonce: account}, nil
}

// A checked answer at a confirmed block retires the answers kept above it at older blocks: nonces only grow.
func RetireContradictedAnswers(
	db *gorm.DB, blockchainID uuid.UUID, address string, answer AccountNonceAt, provider string,
) error {
	var retired []uuid.UUID
	if err := db.Raw(`
		UPDATE evm_nonce_consumption_proofs AS proof
		   SET retired_at = clock_timestamp()
		  FROM chain_blocks AS kept, chain_blocks AS newer
		 WHERE kept.id = proof.block_id AND kept.blockchain_id = proof.blockchain_id
		   AND kept.position = proof.block_position AND kept.block_hash = proof.block_hash
		   AND kept.status = 'canonical'
		   AND newer.id = ? AND newer.blockchain_id = proof.blockchain_id AND newer.position = ?
		   AND newer.block_hash = ? AND newer.status = 'canonical'
		   AND newer.position <= evm_confirmed_position(proof.blockchain_id)
		   AND proof.blockchain_id = ? AND proof.address = ? AND proof.account_nonce > ?::numeric
		   AND proof.block_position < newer.position
		   AND proof.retired_at IS NULL
		   -- Each transaction the address sent that landed by the newer block took a nonce: an answer below them is none.
		   AND ?::numeric >= (
		       SELECT count(*)
		         FROM chain_transactions AS sent
		         JOIN chain_blocks AS block
		           ON block.id = sent.inclusion_block_id AND block.blockchain_id = sent.blockchain_id
		          AND block.status = 'canonical' AND block.position <= newer.position
		        WHERE sent.blockchain_id = proof.blockchain_id AND sent.sender_address = proof.address)
		RETURNING proof.id`,
		answer.BlockID, answer.BlockPosition, answer.BlockHash, blockchainID, strings.ToLower(address),
		strconv.FormatUint(answer.Nonce, 10), strconv.FormatUint(answer.Nonce, 10)).Scan(&retired).Error; err != nil {
		return fmt.Errorf("retire the EVM nonce answers a newer one contradicts: %w", err)
	}
	if len(retired) > 0 {
		applog.L().Warn("a lower EVM nonce answer at a newer confirmed block retired the answers kept above it",
			"blockchain_id", blockchainID, "address", strings.ToLower(address), "account_nonce", answer.Nonce,
			"block_position", answer.BlockPosition, "retired", len(retired), "provider", provider, "proof_ids", retired,
			"cause", "nonces only grow, so the provider answered too high at the earlier block, or answers too low now",
			"next_step", "none if payouts and gas top-ups go out at the next nonce; if a send is then refused as "+
				"nonce too low, fix or replace the node provider (https://fiatless.devforth.io/operate/alerts/payouts#treasurynoncedrift)")
	}
	return nil
}

// While a recovery is open, every network with a current scanner: only this reading sees an old send land or drop.
func (s *Store) recoveryNetworks(ctx context.Context, networkIDs []uuid.UUID) ([]uuid.UUID, error) {
	var recovering []uuid.UUID
	if err := s.db.WithContext(ctx).Raw(`
		SELECT checkpoint.blockchain_id
		  FROM chain_sync_checkpoints AS checkpoint
		 WHERE checkpoint.blockchain_id IN ? AND checkpoint.stream = 'live:evm:canonical:v1'
		   AND `+sqlfrag.HealthyCheckpoint+`
		   AND (SELECT public.recovery_hold_open())
		 ORDER BY checkpoint.blockchain_id`, networkIDs).Scan(&recovering).Error; err != nil {
		return nil, fmt.Errorf("read the EVM networks an open recovery reads: %w", err)
	}
	return recovering, nil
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
			 WHERE blockchain_id = ? AND status = 'queued' AND kind <> 'sweep' AND last_error IS DISTINCT FROM ?`,
			treasuryNonceDriftCode, state.BlockchainID, treasuryNonceDriftCode).Error; err != nil {
			return fmt.Errorf("record the EVM payouts the nonce drift holds back: %w", err)
		}
		return nil
	})
}

func (s *Store) clearNonceDrift(ctx context.Context, state treasuryNonceState, checked bool) error {
	if err := s.db.WithContext(ctx).Exec(`
		DELETE FROM evm_treasury_nonce_drifts WHERE blockchain_id = ? AND address = ?`,
		state.BlockchainID, state.Treasury).Error; err != nil {
		return fmt.Errorf("clear the EVM treasury nonce drift: %w", err)
	}
	if !checked {
		return nil
	}
	// recovery-accept's proof that no transaction of the old database is still on its way, or unread.
	if err := s.db.WithContext(ctx).Exec(`
		INSERT INTO recovery_send_readings (hold_id, blockchain_id)
		SELECT id, ? FROM recovery_holds WHERE accepted_at IS NULL
		ON CONFLICT (hold_id, blockchain_id) DO NOTHING`, state.BlockchainID).Error; err != nil {
		return fmt.Errorf("record the EVM treasury nonce reading for the open recovery: %w", err)
	}
	return nil
}

// Before the claim: a pending nonce above the cursor holds the network back, since signing above it could leave a gap
// no lane fills, until an answer read below the followed reorg depth equals it: at once where the node keeps that
// state, else once an answer read at the confirmed block has sunk there. An answer above it shows the pending answer
// stale, as does one above the cursor when pending is not. Held, unread or unproven, the network claims nothing this
// tick and its drift row names why.
func (w *Worker) readTreasuryNonces(ctx context.Context, reading treasuryReading) (map[uuid.UUID]treasuryNonce, error) {
	networkIDs, _ := reading.ids()
	recovering, recoveryErr := w.store.recoveryNetworks(ctx, w.networkIDs)
	for _, networkID := range recovering {
		if !slices.Contains(networkIDs, networkID) {
			networkIDs = append(networkIDs, networkID)
		}
	}
	nonces := make(map[uuid.UUID]treasuryNonce, len(networkIDs))
	if len(networkIDs) == 0 {
		return nonces, recoveryErr
	}
	states, err := w.store.treasuryNonceStates(ctx, networkIDs, w.reorgDepth)
	if err != nil {
		for _, networkID := range networkIDs {
			reading.drop(networkID)
		}
		return nonces, errors.Join(recoveryErr, err)
	}
	failed := []error{recoveryErr}
	for _, state := range states {
		nonce, drifted, err := w.readTreasuryNonce(ctx, state)
		if err != nil || drifted {
			reading.drop(state.BlockchainID)
		}
		if drifted {
			applog.L().Warn("an EVM treasury pending nonce the gateway did not allocate holds its payouts back",
				"blockchain_id", state.BlockchainID, "pending_nonce", nonce.pending, "next_nonce", state.Cursor)
			failed = append(failed, w.store.recordNonceDrift(ctx, state, nonce.pending))
		}
		if err != nil {
			failed = append(failed, fmt.Errorf("read the EVM treasury nonce of %s: %w", state.BlockchainID, err))
		}
		if err != nil || drifted {
			continue
		}
		nonces[state.BlockchainID] = nonce
		failed = append(failed, w.store.clearNonceDrift(ctx, state, nonce.checked || nonce.spent != nil))
	}
	return nonces, errors.Join(failed...)
}

// Drifted with an error too: a node that cannot answer at the confirmed block leaves the network held, and named.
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
	if err := w.supersedeKeptAnswers(readContext, network, treasury, state, max(pending, cursor)); err != nil {
		// Its error holds the network; a nonce at or below the cursor has not drifted.
		return nonce, pending > cursor, err
	}
	if pending <= cursor {
		db := w.store.db.WithContext(ctx)
		// An answer kept earlier showing the cursor's nonce taken holds whatever the node answers now, unread included.
		kept, err := KeptAnswerPast(db, state.BlockchainID, state.Treasury, cursor)
		if err != nil {
			return nonce, false, err
		}
		if kept != nil {
			warnStalePendingNonce(state.BlockchainID, pending, kept.Nonce, kept.BlockPosition)
			return treasuryNonce{pending: kept.Nonce}, true, nil
		}
		nonce, held := w.heldAtCursor(readContext, network, treasury, state, nonce, cursor)
		// A deposit's unread answer holds it with nothing to keep: only an answer past the cursor is kept.
		if !held || state.BlockID == nil || nonce.pending <= cursor {
			return nonce, held, nil
		}
		return nonce, true, RecordNonceConsumption(db, ConsumedNonceCheck{
			BlockchainID: state.BlockchainID, Address: state.Treasury, Nonce: state.Cursor,
			BlockID: *state.BlockID, BlockPosition: *state.BlockPosition, BlockHash: *state.BlockHash,
			ReorgDepth: w.reorgDepth,
		}, nonce.pending, network.Provider, w.owner)
	}
	recorded, sunk, err := RecordedNonceProof(
		w.store.db.WithContext(ctx), state.BlockchainID, state.Treasury, pending, w.reorgDepth, math.MaxInt64)
	switch {
	case err != nil:
		return nonce, true, err
	case recorded != nil && recorded.Nonce > pending:
		warnStalePendingNonce(state.BlockchainID, pending, recorded.Nonce, recorded.BlockPosition)
		return nonce, true, nil
	case recorded != nil && sunk:
		if held, err := w.heldAtConfirmedBlock(readContext, network, treasury, state, pending); held {
			return nonce, true, err
		}
		nonce.spent = recorded
		return nonce, false, nil
	}
	if state.SunkID != nil && state.SunkPosition != nil && state.SunkHash != nil && common.IsHexHash(*state.SunkHash) {
		// Half the read's time at most, so a node slow to refuse state it lacks leaves the confirmed block its turn.
		sunkContext, cancelSunk := context.WithTimeout(readContext, w.observationTimeout/2)
		account, err := NonceAtCanonicalBlock(sunkContext, network.Node, treasury, common.HexToHash(*state.SunkHash))
		cancelSunk()
		// Counts at once, and is kept as the proof: the next tick finds it recorded, and a recovery's accept reads it with
		// no payout to prepare. A node without that state answers at the confirmed block.
		if err == nil && account == pending {
			if held, err := w.heldAtConfirmedBlock(readContext, network, treasury, state, pending); held {
				return nonce, true, err
			}
			if err := RecordNonceConsumption(w.store.db.WithContext(ctx), ConsumedNonceCheck{
				BlockchainID: state.BlockchainID, Address: state.Treasury, Nonce: strconv.FormatUint(pending-1, 10),
				BlockID: *state.SunkID, BlockPosition: *state.SunkPosition, BlockHash: *state.SunkHash,
				ReorgDepth: w.reorgDepth,
			}, account, network.Provider, w.owner); err != nil {
				return nonce, true, err
			}
			nonce.spent = &AccountNonceAt{
				BlockID: *state.SunkID, BlockPosition: *state.SunkPosition, BlockHash: *state.SunkHash,
				ReorgDepth: w.reorgDepth, Nonce: account,
			}
			return nonce, false, nil
		}
	}
	if recorded != nil {
		// Read already: it waits to sink.
		return nonce, true, nil
	}
	if state.BlockID == nil || state.BlockPosition == nil || state.BlockHash == nil ||
		!common.IsHexHash(*state.BlockHash) {
		return nonce, true, nil
	}
	account, err := NonceAtCanonicalBlock(readContext, network.Node, treasury, common.HexToHash(*state.BlockHash))
	if err != nil {
		return nonce, true, &nodeRequestError{"read the EVM treasury nonce at the confirmed block", err}
	}
	if account < pending {
		return nonce, true, nil
	}
	// Kept as the proof; it adopts the nonce once its block has sunk, on a later tick.
	return nonce, true, RecordNonceConsumption(w.store.db.WithContext(ctx), ConsumedNonceCheck{
		BlockchainID: state.BlockchainID, Address: state.Treasury, Nonce: strconv.FormatUint(pending-1, 10),
		BlockID: *state.BlockID, BlockPosition: *state.BlockPosition, BlockHash: *state.BlockHash,
		ReorgDepth: w.reorgDepth,
	}, account, network.Provider, w.owner)
}

// Once the confirmed block is newer than a kept answer above both counts, a lower answer read there retires it.
func (w *Worker) supersedeKeptAnswers(
	ctx context.Context, network Network, treasury common.Address, state treasuryNonceState, above uint64,
) error {
	db := w.store.db.WithContext(ctx)
	kept, err := KeptAnswerPast(db, state.BlockchainID, state.Treasury, above)
	if err != nil || kept == nil || state.BlockID == nil || state.BlockPosition == nil ||
		*state.BlockPosition <= kept.BlockPosition {
		return err
	}
	account, err := w.nonceAtConfirmedBlock(ctx, network, treasury, state)
	if err != nil || account >= kept.Nonce {
		return nil
	}
	return RetireContradictedAnswers(db, state.BlockchainID, state.Treasury, AccountNonceAt{
		BlockID: *state.BlockID, BlockPosition: *state.BlockPosition, BlockHash: *state.BlockHash, Nonce: account,
	}, network.Provider)
}

// An answer below the gateway's own transactions there is none: a node without the block may answer 0 (ethrex does).
func (w *Worker) nonceAtConfirmedBlock(
	ctx context.Context, network Network, treasury common.Address, state treasuryNonceState,
) (uint64, error) {
	if state.BlockPosition == nil || state.BlockHash == nil || !common.IsHexHash(*state.BlockHash) {
		return 0, errNoConfirmedBlock
	}
	account, err := NonceAtCanonicalBlock(ctx, network.Node, treasury, common.HexToHash(*state.BlockHash))
	if err != nil {
		return 0, &nodeRequestError{"read the EVM treasury nonce at the confirmed block", err}
	}
	if err := CheckOwnNonces(
		w.store.db.WithContext(ctx), state.BlockchainID, state.Treasury, *state.BlockPosition, account); err != nil {
		return 0, err
	}
	return account, nil
}

// Before any adoption: an answer at the confirmed block above pending shows pending stale; no answer there holds too.
func (w *Worker) heldAtConfirmedBlock(
	ctx context.Context, network Network, treasury common.Address, state treasuryNonceState, pending uint64,
) (bool, error) {
	account, err := w.nonceAtConfirmedBlock(ctx, network, treasury, state)
	if errors.Is(err, errNoConfirmedBlock) {
		return true, nil
	}
	if err != nil {
		return true, err
	}
	if account > pending {
		warnStalePendingNonce(state.BlockchainID, pending, account, *state.BlockPosition)
		return true, nil
	}
	// Nonces only grow: a newer block showing fewer taken contradicts the older answer, and the cursor never falls back.
	if account < pending {
		applog.L().Warn("the EVM treasury nonce at the confirmed block is below the one an older block showed, so no "+
			"nonce is adopted; fix or replace the node provider (https://fiatless.devforth.io/operate/alerts/payouts#treasurynoncedrift)",
			"blockchain_id", state.BlockchainID, "provider", network.Provider, "pending_nonce", pending,
			"account_nonce", account, "block_position", *state.BlockPosition)
		return true, nil
	}
	return false, nil
}

// Every payout's path: a confirmed block showing the cursor's nonce taken holds the network, the drift naming the nonce
// it shows. It fails open: unread, the payout signs at the cursor as before, warned once per outage, not per tick.
func (w *Worker) heldAtCursor(
	ctx context.Context, network Network, treasury common.Address, state treasuryNonceState, nonce treasuryNonce,
	cursor uint64,
) (treasuryNonce, bool) {
	account, err := w.nonceAtConfirmedBlock(ctx, network, treasury, state)
	if err != nil && state.Deposit {
		return nonce, true
	}
	if err != nil {
		if _, warned := w.unreadConfirmed.LoadOrStore(state.BlockchainID, true); !warned {
			applog.L().Warn("the EVM treasury nonce at the confirmed block went unread, so payouts sign at the "+
				"gateway's next nonce without that check until it reads again; if it persists, fix or replace the "+
				"node provider (https://fiatless.devforth.io/operate/alerts/payouts#treasurynoncedrift)",
				"blockchain_id", state.BlockchainID, "next_nonce", cursor, "error", err)
		}
		return nonce, false
	}
	if _, warned := w.unreadConfirmed.LoadAndDelete(state.BlockchainID); warned {
		applog.L().Info("the EVM treasury nonce at the confirmed block reads again, so payouts are checked against it",
			"blockchain_id", state.BlockchainID)
	}
	if account <= cursor {
		nonce.checked = true
		return nonce, false
	}
	warnStalePendingNonce(state.BlockchainID, nonce.pending, account, *state.BlockPosition)
	return treasuryNonce{pending: account}, true
}

func warnStalePendingNonce(blockchainID uuid.UUID, pending, account uint64, position int64) {
	applog.L().Warn("a stale EVM treasury pending nonce, one the chain has already taken, holds its payouts back; "+
		"if it persists, fix or replace the node provider (https://fiatless.devforth.io/operate/alerts/payouts#treasurynoncedrift)",
		"blockchain_id", blockchainID, "pending_nonce", pending, "account_nonce", account, "block_position", position)
}

// Sends a node refused as "nonce too low", warned once per sending address until one of its sends is accepted.
type NonceTooLowEpisodes struct{ open sync.Map }

// The node's answer err to the signed bytes wire; a refusal names nothing the node said, which can carry its URL.
func (e *NonceTooLowEpisodes) Observe(blockchainID uuid.UUID, wire []byte, err error) {
	if e == nil || err != nil && !nonceTooLow(err) {
		return
	}
	var signed types.Transaction
	if signed.UnmarshalBinary(wire) != nil || signed.ChainId() == nil {
		return
	}
	sender, senderErr := types.Sender(types.LatestSignerForChainID(signed.ChainId()), &signed)
	if senderErr != nil {
		return
	}
	address := strings.ToLower(sender.Hex())
	key := blockchainID.String() + "/" + address
	if err == nil {
		if _, open := e.open.LoadAndDelete(key); open {
			applog.L().Info("the node accepts EVM transactions from the address again after refusing one as nonce too low",
				"blockchain_id", blockchainID, "address", address, "nonce", signed.Nonce())
		}
		return
	}
	if _, open := e.open.LoadOrStore(key, true); open {
		return
	}
	applog.L().Warn("the node refused an EVM transaction as nonce too low: another transaction from the address took "+
		"its nonce, so nothing was sent", "blockchain_id", blockchainID, "address", address, "nonce", signed.Nonce(),
		"tx_hash", strings.ToLower(signed.Hash().Hex()),
		"cause", "a transaction the gateway did not sign, behind a stale pending count or a confirmed-block read "+
			"that went unread",
		"next_step", "none if a later send from the address is accepted; if not, compare the address's nonce on an "+
			"explorer with the node's and fix or replace the provider (https://fiatless.devforth.io/operate/alerts/payouts#treasurynoncedrift, "+
			"or for a deposit address https://fiatless.devforth.io/operate/alerts/sweeps#depositsnotswept)")
}

// Every send of the lane goes through it, so every refusal is observed.
type observedNode struct {
	NodeRPC
	episodes     *NonceTooLowEpisodes
	blockchainID uuid.UUID
}

func (n observedNode) SendRawTransaction(ctx context.Context, wire []byte) (common.Hash, error) {
	hash, err := n.NodeRPC.SendRawTransaction(ctx, wire)
	n.episodes.Observe(n.blockchainID, wire, err)
	return hash, err
}

// geth, Erigon and reth answer "nonce too low", Besu NONCE_TOO_LOW, Nethermind OldNonce.
func nonceTooLow(err error) bool {
	said := strings.NewReplacer(" ", "", "_", "", "-", "").Replace(strings.ToLower(err.Error()))
	return strings.Contains(said, "noncetoolow") || strings.Contains(said, "oldnonce")
}
