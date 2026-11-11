package evmsweep

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"fiatless/internal/applog"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The lamports a network's sweeps and payouts in flight hold, as the payout gate counts them: a payout's SOL, fee and
// rent leave the same lamports. Binds the network twice.
const solanaHeldLamports = `(1000000000 * (
		           COALESCE((SELECT sum(hold.amount) FROM evm_sweep_fee_reservations AS hold
		                      WHERE hold.blockchain_id = ? AND hold.status = 'active'), 0)
		           + COALESCE((SELECT sum(hold.amount) FROM withdrawal_reservations AS hold
		                         JOIN chain_assets AS sol ON sol.id = hold.chain_asset_id AND sol.standard = 'native'
		                        WHERE hold.blockchain_id = ? AND hold.status = 'active'), 0)))`

// A payout or sweep took the fee payer's room between its gate and the native account lock.
var errFeePayerRoomTaken = errors.New("the Solana treasury's room above its rent-exempt minimum was taken")

// The gate again under the native account lock every payout's holds are written under; room nil skips it.
func requireFeePayerRoom(tx *gorm.DB, blockchainID uuid.UUID, room *big.Int) error {
	if room == nil {
		return nil
	}
	var taken bool
	if err := tx.Raw(`SELECT `+solanaHeldLamports+` > ?::numeric`, blockchainID, blockchainID, room.String()).
		Row().Scan(&taken); err != nil {
		return fmt.Errorf("read what the Solana fee payer holds: %w", err)
	}
	if taken {
		return errFeePayerRoomTaken
	}
	return nil
}

// The treasury signs every consolidation as fee payer, and the cluster refuses one it would leave below its
// rent-exempt minimum: while it cannot pay this sweep's fee above that, every active sweep hold and the SOL every
// payout in flight holds, nothing is planned, held or signed, and no attempt is spent. room is what those holds may
// total, for the reservation to check again under the lock.
func (w *SolanaSweepWorker) feePayerShort(
	ctx context.Context, candidate sweepReservationCandidate,
) (room *big.Int, short bool, err error) {
	var item struct {
		Treasury string  `gorm:"column:treasury_address"`
		Mint     *string `gorm:"column:mint"`
		Held     string  `gorm:"column:held"`
	}
	result := w.store.db.WithContext(ctx).Raw(`
		SELECT session.treasury_address,
		       CASE WHEN asset.standard = 'solana_spl' THEN asset.identity->>'mint' END AS mint,
		       `+solanaHeldLamports+`::numeric(78,0)::text AS held
		  FROM evm_sweep_items AS item
		  JOIN evm_sweep_sessions AS session ON session.id = item.session_id
		  JOIN chain_assets AS asset ON asset.id = item.chain_asset_id AND asset.blockchain_id = item.blockchain_id
		 WHERE item.id = ?`, candidate.BlockchainID, candidate.BlockchainID, candidate.ItemID).Scan(&item)
	if result.Error != nil {
		return nil, false, fmt.Errorf("read the Solana sweep's fee payer: %w", result.Error)
	}
	held, ok := new(big.Int).SetString(item.Held, 10)
	if result.RowsAffected != 1 || !ok {
		return nil, false, fmt.Errorf("read the Solana sweep's fee payer: no item %s", candidate.ItemID)
	}
	nodeContext, cancel := context.WithTimeout(ctx, w.nodeTimeout)
	defer cancel()
	treasury, err := w.planning.node.Treasury(nodeContext, item.Treasury)
	if err != nil {
		return nil, false, err
	}
	rent := int64(0)
	if item.Mint != nil {
		// The first sweep of a mint also funds the treasury's token account.
		if rent, err = w.planning.node.TokenAccountRentLamports(nodeContext, item.Treasury, *item.Mint); err != nil {
			return nil, false, err
		}
	}
	fee, err := solanaMaximumFeeLamports(SolanaFeeRequirement{
		LamportsPerSignature: w.planning.lamportsPerSignature, AccountRentLamports: rent,
	})
	if err != nil {
		return nil, false, err
	}
	need := new(big.Int).Add(new(big.Int).SetUint64(treasury.RentExemptLamports), held)
	need.Add(need, big.NewInt(fee))
	lamports := new(big.Int).SetUint64(treasury.Lamports)
	if lamports.Cmp(need) >= 0 {
		if _, was := w.feePayerShortAssets.LoadAndDelete(candidate.ChainAssetID); was {
			applog.L().Info("the Solana treasury can pay a consolidation's fee again: its sweeps resume",
				"network_id", candidate.BlockchainID, "asset_id", candidate.ChainAssetID, "treasury", item.Treasury)
		}
		room = new(big.Int).Sub(lamports, big.NewInt(fee))
		return room.Sub(room, new(big.Int).SetUint64(treasury.RentExemptLamports)), false, nil
	}
	if _, was := w.feePayerShortAssets.LoadOrStore(candidate.ChainAssetID, true); !was {
		applog.L().Warn("the Solana treasury cannot pay a consolidation's fee above its rent-exempt minimum: "+
			"the asset's sweeps wait, unsigned and uncharged",
			"network_id", candidate.BlockchainID, "asset_id", candidate.ChainAssetID, "treasury", item.Treasury,
			"lamports", treasury.Lamports, "rent_exempt_minimum", treasury.RentExemptLamports,
			"held_for_sweeps_and_payouts", held.String(), "fee", fee,
			"shortfall", new(big.Int).Sub(need, lamports).String(),
			"cause", "the treasury signs every consolidation as its fee payer, and the cluster refuses a fee payer "+
				"the fee would leave below its rent-exempt minimum: a fresh treasury that never held SOL, one "+
				"payouts, fees or a transfer elsewhere have drained, or one whose SOL the payouts in flight hold",
			"next_step", "send the treasury at least the shortfall in SOL, then press Count for it on the console's "+
				"Home page so the ledger has it; the sweeps resume by themselves "+
				"(DepositsNotSwept in docs/runbooks/lane-backlog-alerts.md)")
	}
	return nil, true, nil
}
