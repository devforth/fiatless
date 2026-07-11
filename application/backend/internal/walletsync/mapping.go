package walletsync

import (
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"fiatless/internal/models"
)

// TransferEvent is one provider-observed transfer after decoding: a positive
// ledger-unit amount plus its raw endpoints. Fee is the (native-denominated)
// transaction fee, applied to the debit side only.
type TransferEvent struct {
	TxID      string
	From      string
	To        string
	Amount    decimal.Decimal
	Fee       decimal.Decimal
	BlockTime *time.Time
	Reverted  bool
}

// MapTransfer turns one observed transfer into its ledger movements, given
// which addresses are controlled. The shapes intentionally mirror the existing
// writers so the dedup identity lines up: an incoming transfer matches what
// the block scanner writes, and a controlled-to-controlled transfer produces
// the same debit/credit pair as TransactionRepository.RecordInternalTransfer —
// so a sweep observed on-chain dedupes against its already-recorded rows.
//
// Dropped without movements: reverted rows, non-positive amounts, transfers
// where neither side is controlled, and controlled self-transfers (net zero).
func MapTransfer(ev TransferEvent, tokenID uuid.UUID, controlled func(string) bool) []Movement {
	if ev.Reverted || !ev.Amount.IsPositive() {
		return nil
	}
	fromControlled := controlled(ev.From)
	toControlled := controlled(ev.To)
	if fromControlled && toControlled && ev.From == ev.To {
		return nil
	}

	var out []Movement
	if fromControlled {
		out = append(out, Movement{
			TxID:          ev.TxID,
			TokenID:       tokenID,
			LedgerAddress: ev.From,
			Amount:        ev.Amount.Neg(),
			Fee:           ev.Fee,
			Type:          models.TransactionTypeWithdraw,
			BlockTime:     ev.BlockTime,
		})
	}
	if toControlled {
		out = append(out, Movement{
			TxID:          ev.TxID,
			TokenID:       tokenID,
			LedgerAddress: ev.To,
			Amount:        ev.Amount,
			Fee:           decimal.Zero,
			Type:          models.TransactionTypeDeposit,
			BlockTime:     ev.BlockTime,
		})
	}
	return out
}
