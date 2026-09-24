package treasurycustody

import (
	"math/big"

	"github.com/shopspring/decimal"
)

// What a network's payout gates hold per send, in the native asset's atomic units. A network without a
// payout lane has none, and pays nothing.
type PayoutCeiling struct {
	// Held with every payout, and needed on the treasury above a native amount.
	Fee *big.Int
	// What a token payout needs of the native asset on the treasury.
	TokenFee *big.Int
	// What the ledger check holds for the fee; EVM holds one wei before pricing, Bitcoin none.
	LedgerFee *big.Int
	// The native balance the treasury must keep.
	Floor *big.Int
	// Bitcoin, as its gate prices coins: the fee rate ceiling, a payout's fixed size, one treasury coin's
	// size, and how many coins selection takes at most.
	SatPerVByte, FixedVBytes, InputVBytes int64
	MaxInputs                             int
}

// A family's gate inputs for one asset, in asset units. Treasury figures are nil when nothing read them.
type PayableInputs struct {
	Namespace string
	// Only the standards a family's payout lane sends.
	Payable        bool
	Native         bool
	NativeDecimals int32
	Ceiling        *PayoutCeiling
	// Posted to the active account, less every active hold: what a new payout's reservation may take.
	Ledger, NativeLedger decimal.Decimal
	// On chain: the asset, and the native asset that pays the fee (XRPL: already above its reserve).
	Treasury, NativeTreasury *decimal.Decimal
	// Held by payouts in flight and consolidation fees; the chain still shows that money.
	Held, NativeHeld decimal.Decimal
	// XRPL: an issuer's own currency is not limited by a line.
	Unlimited bool
	// Bitcoin: the treasury's selectable coins, in satoshis.
	Coins []int64
}

// The largest amount a new payout can take now: never above what the ledger check or the family's
// treasury gate admits, net of the fee ceiling and the floor.
func Payable(in PayableInputs) decimal.Decimal {
	if in.Ceiling == nil || !in.Payable {
		return decimal.Zero
	}
	ledgerFee := atomic(in.Ceiling.LedgerFee, in.NativeDecimals)
	var bound decimal.Decimal
	switch in.Namespace {
	case "bip122":
		bound = decimal.Min(in.Ledger, bitcoinFundable(in.Coins, *in.Ceiling))
	case "xrpl", "solana", "tron", "eip155":
		if in.NativeTreasury == nil {
			return decimal.Zero
		}
		room := in.NativeTreasury.Sub(in.NativeHeld).Sub(atomic(in.Ceiling.Floor, in.NativeDecimals))
		if in.Native {
			bound = decimal.Min(in.Ledger.Sub(ledgerFee), room.Sub(atomic(in.Ceiling.Fee, in.NativeDecimals)))
			break
		}
		if in.NativeLedger.LessThan(ledgerFee) || room.LessThan(atomic(in.Ceiling.TokenFee, in.NativeDecimals)) {
			return decimal.Zero
		}
		bound = in.Ledger
		if !in.Unlimited {
			if in.Treasury == nil {
				return decimal.Zero
			}
			bound = decimal.Min(bound, in.Treasury.Sub(in.Held))
		}
	default:
		return decimal.Zero
	}
	if bound.IsNegative() {
		return decimal.Zero
	}
	return bound
}

// Largest first, as selection takes them: the best prefix's value net of its fee at the ceiling rate.
func bitcoinFundable(coins []int64, ceiling PayoutCeiling) decimal.Decimal {
	best, funded := int64(0), int64(0)
	for index, coin := range coins {
		if index >= ceiling.MaxInputs {
			break
		}
		funded += coin
		if net := funded - ceiling.SatPerVByte*(ceiling.FixedVBytes+int64(index+1)*ceiling.InputVBytes); net > best {
			best = net
		}
	}
	return decimal.New(best, -8)
}

func atomic(units *big.Int, decimals int32) decimal.Decimal {
	if units == nil {
		return decimal.Zero
	}
	return decimal.NewFromBigInt(units, -decimals)
}
