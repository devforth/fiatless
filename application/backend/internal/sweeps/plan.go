package sweeps

import (
	"math/big"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/evmoutbound"
)

// What one wallet's asset is worth sweeping: the planner writes its rows, or its verdict, from it.
type Plan struct {
	Verdict Verdict
	// What reaches the destination; zero unless the verdict is VerdictTransfer.
	Amount *big.Int
	// The fee hold: every leg's ceiling together; zero when nothing was priced.
	MaxFee *big.Int
	// The transfer last, behind the gas top-up it needs, if any.
	Legs []Leg
	// Set once a fee was priced: a balance at or below its minimum asks the node nothing.
	Quote *Quote
}

type Verdict string

const (
	VerdictTransfer       Verdict = "transfer"
	VerdictZeroBalance    Verdict = "zero_balance"
	VerdictBelowThreshold Verdict = "below_threshold"
	// The token refuses the source's transfer: a frozen deposit or a paused token.
	VerdictTokenRefused Verdict = "token_refused"
	// XRPL: the treasury cannot receive it (RequireDest, DepositAuth, or unfunded below the reserve).
	VerdictTreasuryRefuses Verdict = "treasury_refuses"
	// The transfer is priced over the operator's own limit. Tron: the token leg's fee limit is over
	// TRON_OUTBOUND_FEE_LIMIT_SUN at today's energy price. EVM: a leg's gas limit or total fee is over the network's.
	VerdictFeeAboveCap Verdict = "fee_above_cap"
	// Solana: the treasury, every sweep's fee payer, cannot pay one more above its rent-exempt minimum.
	VerdictFeePayerShort Verdict = "fee_payer_short"
)

type LegKind string

const (
	LegGasTopUp LegKind = "gas_top_up"
	LegTransfer LegKind = "transfer"
)

type Leg struct {
	Kind     LegKind
	From, To string
	// The native the leg moves: a top-up's shortfall, a native sweep's amount, zero for a token.
	Value *big.Int
	// A token transfer's bytes, priced as signed; nil for native.
	Data   []byte
	MaxFee *big.Int
	// EVM only: what the leg signs under, and the L1 data fee MaxFee holds beside it.
	EVM       *evmoutbound.TransferFeeEstimate
	RollupFee *big.Int
}

// When and where a fee was priced.
type Quote struct {
	// The database's clock, stamped before the node is asked: the round trip counts against freshness.
	StartedAt time.Time
	// The canonical block the balance was read at, which the fee is anchored to.
	BlockHash     string
	BlockPosition int64
	// EVM only.
	BaseFee *big.Int
}

// One wallet's asset as pricing reads it, every amount atomic.
type Holding struct {
	// Destination receives the asset: the treasury for a sweep, for a held payment the address the shop named. The
	// treasury stays who tops the source up and, on Solana, pays the fee.
	Source, Treasury, Destination string
	// The canonical block the balance is projected to.
	BlockHash     string
	BlockPosition int64
	// The least of the ledger's balance and the node's: what may be swept.
	Ceiling         *big.Int
	Minimum, Retain *big.Int
	// A token: its contract or mint, its scale, and the source's native that pays its leg.
	Token         string
	TokenDecimals int
	NativeCeiling *big.Int
}

// A held payment on its way to the address the shop named, not a sweep.
func (holding Holding) returned() bool { return holding.Destination != holding.Treasury }

// The database's clock; a quote's start is stamped by it, never the app's.
type Clock func() (time.Time, error)

// ceiling = retain + maxFee + amount, the money the schema checks; a nil maxFee has no fee term (a token's, or a fee
// another account pays). An amount equal to the minimum is below it.
func Amount(ceiling, minimum, retain, maxFee *big.Int) (Verdict, *big.Int) {
	if ceiling.Sign() == 0 {
		return VerdictZeroBalance, new(big.Int)
	}
	available := new(big.Int).Sub(ceiling, retain)
	if maxFee != nil {
		available.Sub(available, maxFee)
	}
	if available.Sign() <= 0 || available.Cmp(minimum) <= 0 {
		return VerdictBelowThreshold, new(big.Int)
	}
	return VerdictTransfer, available
}

// Only a balance above its minimum after retain is priced; its fee may still leave it below.
func NeedsFee(ceiling, minimum, retain *big.Int) bool {
	if ceiling.Sign() == 0 {
		return false
	}
	return new(big.Int).Sub(ceiling, retain).Cmp(minimum) > 0
}

// The native a source lacks for its token leg's fee ceiling, measured against the observed native ceiling: the
// treasury's top-up.
func TopUpShortfall(tokenMaxFee, nativeCeiling *big.Int) *big.Int {
	shortfall := new(big.Int).Sub(tokenMaxFee, nativeCeiling)
	if shortfall.Sign() < 0 {
		shortfall.SetInt64(0)
	}
	return shortfall
}

func Lower(left, right *big.Int) *big.Int {
	lower := new(big.Int).Set(left)
	if right.Cmp(lower) < 0 {
		lower.Set(right)
	}
	return lower
}

// One-sided: head may exceed confirmed (later deposits) but never fall short; the lane mutex owns spending.
func HeadCovers(head, confirmed *big.Int) bool {
	if head == nil || confirmed == nil {
		return false
	}
	if head.Sign() < 0 || confirmed.Sign() < 0 {
		return false
	}
	return head.Cmp(confirmed) >= 0
}

func validAtomic(value *big.Int) bool {
	return value != nil && value.Sign() >= 0 && value.BitLen() <= 256
}
