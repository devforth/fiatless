package outbound

import (
	"context"
	"fmt"
	"math/big"
	"sort"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// One asset a payout lane read at its treasury, atomic: its balance, and for its network's coin the fee a payout holds.
type TreasuryRead struct {
	AssetID     uuid.UUID
	Atomic, Fee *big.Int
}

// The lane's gate solved for the amount, one row per read asset whose network's coin was read too: fundable, the most
// the treasury funds net of held (nil for none) and the fee; covered, the most the ledger covers net of its holds and
// ledgerFee. A payout above fundable and within covered is one the gate holds back. One statement, never a payout row.
func RecordTreasuryHeadroom(ctx context.Context, db *gorm.DB, read []TreasuryRead, held *Holds, ledgerFee *big.Int) error {
	rows := make([]string, 0, len(read)+1)
	for _, asset := range read {
		if asset.Atomic != nil && asset.Atomic.Sign() >= 0 && asset.Fee != nil && asset.Fee.Sign() >= 0 {
			rows = append(rows, fmt.Sprintf("('%s'::uuid, %s::numeric, %s::numeric)", asset.AssetID, asset.Atomic,
				asset.Fee))
		}
	}
	if len(rows) == 0 {
		return nil
	}
	sort.Strings(rows)
	treasuryHeld := func(asset string) string {
		if held == nil {
			return "0"
		}
		return held.Held(asset)
	}
	fee := "0"
	if ledgerFee != nil {
		fee = ledgerFee.String()
	}
	// Units are atomic times power(10, -decimals): numeric division rounds past 16 significant digits.
	return db.WithContext(ctx).Exec(`
		WITH reading (chain_asset_id, atomic, fee) AS (VALUES ` + strings.Join(rows, ", ") + `)
		INSERT INTO treasury_payout_headroom AS headroom (blockchain_id, chain_asset_id, fundable, covered, read_at)
		SELECT part.blockchain_id, part.id,
		       GREATEST(CASE WHEN part.is_native THEN part.gas - part.fee
		                     WHEN part.gas >= part.fee THEN part.funds ELSE 0 END, 0),
		       GREATEST(CASE WHEN part.is_native THEN part.gas_ledger - part.ledger_fee
		                     WHEN part.gas_ledger >= part.ledger_fee THEN part.ledger ELSE 0 END, 0),
		       clock_timestamp()
		  FROM (SELECT asset.blockchain_id, asset.id, asset.id = native.id AS is_native,
		               gas.atomic * power(10::numeric, -native.decimals) - ` + treasuryHeld("native.id") + ` AS gas,
		               gas.fee * power(10::numeric, -native.decimals) AS fee,
		               funds.atomic * power(10::numeric, -asset.decimals) - ` + treasuryHeld("asset.id") + ` AS funds,
		               ` + ledgerPostedLess("native.id", ledgerHolds.Held("native.id")) + ` AS gas_ledger,
		               ` + ledgerPostedLess("asset.id", ledgerHolds.Held("asset.id")) + ` AS ledger,
		               ` + fee + `::numeric * power(10::numeric, -native.decimals) AS ledger_fee
		          FROM chain_assets AS asset
		          JOIN chain_assets AS native
		            ON native.blockchain_id = asset.blockchain_id AND native.standard = 'native'
		          JOIN reading AS funds ON funds.chain_asset_id = asset.id
		          JOIN reading AS gas ON gas.chain_asset_id = native.id
		         WHERE asset.decimals IS NOT NULL AND native.decimals IS NOT NULL
		        -- Each held total once per statement: pulled up, every reference would read the holds again.
		        OFFSET 0) AS part
		 -- One lock order for every replica's write.
		 ORDER BY part.blockchain_id, part.id
		ON CONFLICT (blockchain_id, chain_asset_id) DO UPDATE
		   SET fundable = EXCLUDED.fundable, covered = EXCLUDED.covered, read_at = EXCLUDED.read_at`).Error
}
