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
	// The most preparation holds on the ledger for the fee; Bitcoin prices it per prefix of coins.
	LedgerFee *big.Int
	// The native balance the treasury must keep.
	Floor *big.Int
	// Bitcoin, as its gate prices coins: the fee rate ceiling, a payout's fixed size, one treasury coin's
	// size, and how many coins selection takes at most.
	SatPerVByte, FixedVBytes, InputVBytes int64
	MaxInputs                             int
	// Bitcoin: the ledger also holds a change output's fee, or the dust change a miner takes instead.
	ChangeVBytes, ChangeDust int64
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
		bound = bitcoinFundable(in.Ledger, in.Coins, *in.Ceiling)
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

// Largest first, as selection takes them: the best prefix, each net of what its payout holds at the ceiling rate,
// on the coins and on the ledger. Selection may take a shorter prefix, which holds less.
func bitcoinFundable(ledger decimal.Decimal, coins []int64, ceiling PayoutCeiling) decimal.Decimal {
	best, funded := decimal.Zero, int64(0)
	for index, coin := range coins {
		if index >= ceiling.MaxInputs {
			break
		}
		funded += coin
		fee := ceiling.SatPerVByte * (ceiling.FixedVBytes + int64(index+1)*ceiling.InputVBytes)
		held := fee + ceiling.SatPerVByte*ceiling.ChangeVBytes + ceiling.ChangeDust
		if net := decimal.Min(decimal.New(funded-fee, -8), ledger.Sub(decimal.New(held, -8))); net.GreaterThan(best) {
			best = net
		}
	}
	return best
}

func atomic(units *big.Int, decimals int32) decimal.Decimal {
	if units == nil {
		return decimal.Zero
	}
	return decimal.NewFromBigInt(units, -decimals)
}
