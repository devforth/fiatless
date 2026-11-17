package evmsweep

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"sync"
	"time"

	"fiatless/internal/applog"
	"fiatless/internal/evmoutbound"
	"fiatless/internal/models"
	"fiatless/internal/treasurycustody"
	"fiatless/internal/tronoutbound"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A token with sweeps queued, and since when its treasury_transfer_refusals row holds them, if it does.
type treasuryProbeTarget struct {
	SessionID    uuid.UUID  `gorm:"column:session_id"`
	BlockchainID uuid.UUID  `gorm:"column:blockchain_id"`
	ChainAssetID uuid.UUID  `gorm:"column:chain_asset_id"`
	Symbol       string     `gorm:"column:symbol"`
	Contract     string     `gorm:"column:contract_address"`
	Treasury     string     `gorm:"column:treasury_address"`
	RefusedAt    *time.Time `gorm:"column:refused_at"`
	// The observation's block, for a probe at the plan's own block.
	BlockHash string `gorm:"column:block_hash"`
}

// Whether the token refuses the treasury's own transfer; an error is no answer.
type treasuryProbe func(context.Context, treasuryProbeTarget) (bool, error)

// Once per token with sweeps queued, before any is planned: the token's refusal of its own treasury (an issuer's
// freeze or pause) holds them all uncharged, a passing probe lifts the hold, and no answer changes nothing.
func (s *Store) holdRefusedTreasuries(
	ctx context.Context, networkIDs []uuid.UUID, standard models.AssetStandard, probe treasuryProbe,
) error {
	var targets []treasuryProbeTarget
	// One target per token: a following session drains beside an earlier one, and the probe answers for the token.
	if err := s.db.WithContext(ctx).Raw(`
		SELECT DISTINCT ON (session.blockchain_id, session.chain_asset_id)
		       session.id AS session_id, session.blockchain_id, session.chain_asset_id,
		       COALESCE(coin.symbol, '') AS symbol, asset.identity->>'contract_address' AS contract_address,
		       session.treasury_address,
		       (SELECT refusal.refused_at FROM treasury_transfer_refusals AS refusal
		         WHERE refusal.blockchain_id = session.blockchain_id
		           AND refusal.chain_asset_id = session.chain_asset_id) AS refused_at
		  FROM evm_sweep_sessions AS session
		  JOIN chain_assets AS asset
		    ON asset.id = session.chain_asset_id AND asset.blockchain_id = session.blockchain_id
		  JOIN coins AS coin ON coin.id = asset.coin_id
		 WHERE session.blockchain_id IN ? AND session.status = 'planned' AND session.completed_at IS NULL
		   AND asset.standard = ?
		   AND EXISTS (SELECT 1 FROM evm_sweep_items AS item
		                WHERE item.session_id = session.id AND item.status = 'queued'
		                  AND item.skip_reason_code IS NULL)
		 ORDER BY session.blockchain_id, session.chain_asset_id, session.created_at, session.id`,
		networkIDs, standard).Scan(&targets).Error; err != nil {
		return fmt.Errorf("select the tokens whose treasury transfer to probe: %w", err)
	}
	for _, target := range targets {
		refused, err := probe(ctx, target)
		if err != nil || refused == (target.RefusedAt != nil) {
			continue
		}
		if refused {
			if err := s.recordTreasuryHold(ctx, target); err != nil {
				return err
			}
			continue
		}
		// Only the row this pass read: a refusal recorded since may have seen a newer block.
		lifted, err := treasurycustody.LiftTransferRefusal(
			ctx, s.db, target.BlockchainID, target.ChainAssetID, *target.RefusedAt,
		)
		if err != nil {
			return err
		}
		if lifted {
			applog.L().Info("the token accepts the treasury's own transfer again: its sweeps resume",
				"network_id", target.BlockchainID, "asset_id", target.ChainAssetID, "symbol", target.Symbol)
		}
	}
	return nil
}

func (s *Store) recordTreasuryHold(ctx context.Context, target treasuryProbeTarget) error {
	if err := treasurycustody.RecordTransferRefusal(
		ctx, s.db, target.BlockchainID, target.ChainAssetID, true,
	); err != nil {
		return err
	}
	applog.L().Warn("the token refuses the treasury's own transfer: its sweeps wait, uncharged, "+
		"\"Ready to pay out\" reads 0 and its payouts fail as "+treasurycustody.TokenRefusesTreasury,
		"network_id", target.BlockchainID, "asset_id", target.ChainAssetID, "symbol", target.Symbol,
		"contract", target.Contract, "treasury", target.Treasury,
		"cause", "the token reverts the treasury's transfer to itself of nothing and of 1 unit, as under its "+
			"issuer's freeze of the treasury or a pause of the token, or as a token that refuses any transfer "+
			"of nothing does while the treasury holds none of it",
		"next_step", "settle it with the issuer, or send the treasury 1 unit of a token that refuses a "+
			"transfer of nothing; the sweeps resume by themselves once the token accepts the treasury's own "+
			"transfer (docs/runbooks/lane-backlog-alerts.md, DepositsNotSwept)")
	return nil
}

// The encoders refuse a zero amount, so the probe clears the amount word's last byte of 1.
func zeroAmount(data []byte, err error) ([]byte, error) {
	if err == nil {
		data[len(data)-1] = 0
	}
	return data, err
}

// The treasury's transfer to itself of nothing, then, if that is refused, of 1 unit: some tokens refuse any transfer
// of nothing, while a freeze or a pause refuses both.
func refusesTheTreasury(encode func(*big.Int) ([]byte, error), refuses func([]byte) (bool, error)) (bool, error) {
	nothing, err := zeroAmount(encode(big.NewInt(1)))
	if err != nil {
		return false, err
	}
	if refused, err := refuses(nothing); err != nil || !refused {
		return false, err
	}
	one, err := encode(big.NewInt(1))
	if err != nil {
		return false, err
	}
	return refuses(one)
}

// At the reference this pass reads; the block it answered at, so a plan at that block need not ask again.
func (w *SweepWorker) probeTreasury(ctx context.Context, target treasuryProbeTarget) (bool, string, error) {
	network, ok := w.networks[target.BlockchainID]
	if !ok {
		return false, "", ErrSweepWorkerUnwired
	}
	var block nativeObservationBlock
	older := false
	if err := w.planning.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		session, err := lockNativeObservationSession(tx, target.SessionID, false)
		if err != nil {
			return err
		}
		if _, block, err = lockNativeObservationReference(tx, session); err != nil || target.RefusedAt == nil {
			return err
		}
		// The payout lane writes the refusal it saw at the head: a block from before the row cannot lift it.
		return tx.Raw(`SELECT COALESCE(block_time <= ?, TRUE) FROM chain_blocks WHERE id = ?`,
			*target.RefusedAt, block.ID).Scan(&older).Error
	}); err != nil {
		return false, "", err
	}
	if older {
		return true, "", nil
	}
	refused, err := w.treasuryRefusesAt(ctx, network, target, block.BlockHash)
	if err != nil {
		return false, block.BlockHash, &SweepWorkerNodeError{cause: err}
	}
	return refused, block.BlockHash, nil
}

// The plan simulates at its observation's block, so a token is reserved only if the treasury's own transfer passes
// there too; a refusal holds it, uncharged, and no answer leaves the wallet waiting, uncharged, until there is one.
func (w *SweepWorker) holdAtObservation(
	ctx context.Context, network SweepWorkerNetwork, observationID uuid.UUID, accepted map[uuid.UUID]string,
) (bool, error) {
	var target treasuryProbeTarget
	result := w.planning.db.WithContext(ctx).Raw(`
		SELECT session.id AS session_id, session.blockchain_id, session.chain_asset_id,
		       COALESCE(coin.symbol, '') AS symbol, asset.identity->>'contract_address' AS contract_address,
		       session.treasury_address, observation.block_hash
		  FROM evm_sweep_erc20_balance_observations AS observation
		  JOIN evm_sweep_items AS item ON item.id = observation.evm_sweep_item_id
		  JOIN evm_sweep_sessions AS session ON session.id = item.session_id
		  JOIN chain_assets AS asset
		    ON asset.id = session.chain_asset_id AND asset.blockchain_id = session.blockchain_id
		  JOIN coins AS coin ON coin.id = asset.coin_id
		 WHERE observation.id = ?`, observationID).Scan(&target)
	if result.Error != nil {
		return false, fmt.Errorf("read the observed token's treasury: %w", result.Error)
	}
	if result.RowsAffected != 1 || strings.EqualFold(accepted[target.ChainAssetID], target.BlockHash) {
		return false, nil
	}
	refused, err := w.treasuryRefusesAt(ctx, network, target, target.BlockHash)
	if err != nil {
		w.warnUnansweredProbe(target, err)
		return true, nil
	}
	if !refused {
		return false, nil
	}
	return true, w.planning.recordTreasuryHold(ctx, target)
}

// Where each family's probe asks: EVM at the block its sweep's plan reads, Tron at the head, where its plan simulates.
const (
	evmProbeAt  = "at its sweep's block"
	tronProbeAt = "at the head"
)

// Ended by the pass's next answer, which every token with a waiting wallet is asked each pass.
func (w *SweepWorker) answeredProbe(target treasuryProbeTarget) {
	answeredProbe(w.unansweredProbes, target, evmProbeAt)
}

func (w *SweepWorker) warnUnansweredProbe(target treasuryProbeTarget, err error) {
	warnUnansweredProbe(w.unansweredProbes, target, evmProbeAt, &SweepWorkerNodeError{cause: err})
}

// The answer may be a refusal, which the hold names; so this says nothing of the sweeps.
func answeredProbe(warned *sync.Map, target treasuryProbeTarget, at string) {
	if _, was := warned.LoadAndDelete(target.ChainAssetID); was {
		applog.L().Info("the token's treasury probe "+at+" answers again",
			"network_id", target.BlockchainID, "asset_id", target.ChainAssetID, "symbol", target.Symbol)
	}
}

// Once a token until it answers again; no refusal is recorded, since none was seen. The caller redacts err.
func warnUnansweredProbe(warned *sync.Map, target treasuryProbeTarget, at string, err error) {
	if _, was := warned.LoadOrStore(target.ChainAssetID, true); was {
		return
	}
	applog.L().Warn("the token's treasury probe "+at+" went unanswered: its sweeps wait, uncharged, until the node "+
		"answers there", "network_id", target.BlockchainID, "asset_id", target.ChainAssetID,
		"symbol", target.Symbol, "contract", target.Contract, "treasury", target.Treasury,
		"block_hash", target.BlockHash, "error", err,
		"cause", "the node did not answer the treasury's own transfer "+at+", where the sweep's plan reads: a "+
			"timeout, a rate limit, or a node that cannot run the call there",
		"next_step", "none if it clears; if it persists, fix or replace the node provider, since only its answer "+
			"tells a frozen treasury from a working one (DepositsNotSwept in docs/runbooks/lane-backlog-alerts.md)")
}

// The treasury's transfer to itself at one block's hash, which that block alone answers.
func (w *SweepWorker) treasuryRefusesAt(
	ctx context.Context, network SweepWorkerNetwork, target treasuryProbeTarget, blockHash string,
) (bool, error) {
	treasury, contract := common.HexToAddress(target.Treasury), common.HexToAddress(target.Contract)
	return refusesTheTreasury(func(amount *big.Int) ([]byte, error) {
		return erc20TransferCalldata(treasury, amount)
	}, func(data []byte) (bool, error) {
		probeContext, cancel := context.WithTimeout(ctx, w.observationTimeout)
		defer cancel()
		_, err := network.views.ERC20Planning.node.CallAtCanonicalHash(probeContext, ethereum.CallMsg{
			From: treasury, To: &contract, Value: new(big.Int), Data: data,
		}, common.HexToHash(blockHash))
		if evmoutbound.IsTokenRefusal(err) {
			return true, nil
		}
		return false, err
	})
}

// Shadows the shared lane's ReserveNext: the TRC-20 gate runs before any candidate is chosen. Only a token whose probe
// this pass accepted is planned: USDT checks the sender alone, so the plan would pass a frozen treasury.
func (w *TronSweepWorker) ReserveNext(ctx context.Context) error {
	if w == nil || ctx == nil {
		return ErrInvalidSweepWorker
	}
	accepted := map[uuid.UUID]bool{}
	if err := w.store.holdRefusedTreasuries(ctx, w.networkIDs, models.AssetStandardTronTRC20,
		func(ctx context.Context, target treasuryProbeTarget) (bool, error) {
			refused, err := w.probeTreasury(ctx, target)
			if err != nil {
				warnUnansweredProbe(w.unansweredProbes, target, tronProbeAt, err)
			} else {
				answeredProbe(w.unansweredProbes, target, tronProbeAt)
				accepted[target.ChainAssetID] = !refused
			}
			return refused, err
		}); err != nil {
		return err
	}
	// Unanswered, refused, or queued while the pass probed the others: each sits the pass out, uncharged.
	waiting, err := w.store.tokensNotAccepted(ctx, w.networkIDs, models.AssetStandardTronTRC20, accepted)
	if err != nil {
		return err
	}
	return w.chainSweepWorker.reserveNext(ctx, waiting)
}

func (s *Store) tokensNotAccepted(
	ctx context.Context, networkIDs []uuid.UUID, standard models.AssetStandard, accepted map[uuid.UUID]bool,
) ([]uuid.UUID, error) {
	var tokens []uuid.UUID
	if err := s.db.WithContext(ctx).Raw(`SELECT id FROM chain_assets WHERE blockchain_id IN ? AND standard = ?`,
		networkIDs, standard).Scan(&tokens).Error; err != nil {
		return nil, fmt.Errorf("list the tokens the treasury probe did not accept: %w", err)
	}
	return slices.DeleteFunc(tokens, func(token uuid.UUID) bool { return accepted[token] }), nil
}

// At the head, as the plan simulates; read as the payout reads it, so Tron USDT's false with its Transfer log passes.
func (w *TronSweepWorker) probeTreasury(ctx context.Context, target treasuryProbeTarget) (bool, error) {
	return refusesTheTreasury(func(amount *big.Int) ([]byte, error) {
		return tronTRC20TransferCalldataFor(target.Treasury, amount)
	}, func(data []byte) (bool, error) {
		probeContext, cancel := context.WithTimeout(ctx, w.nodeTimeout)
		defer cancel()
		_, err := w.planning.node.EstimateEnergyAtHead(probeContext, target.Treasury, target.Contract, data)
		if errors.Is(err, tronoutbound.ErrTransferRefused) {
			return true, nil
		}
		return false, err
	})
}
