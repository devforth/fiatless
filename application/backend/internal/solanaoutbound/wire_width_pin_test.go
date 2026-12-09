package solanaoutbound

import (
	"math/big"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
)

// Admission refuses a payout past ledger.MaxTransferAtomic: the signer carries exactly that much, lamports and SPL.
func TestTheSignerCarriesExactlyTheWireWidthAdmissionAllows(t *testing.T) {
	for _, standard := range []string{"native", "solana_spl"} {
		most := ledger.MaxTransferAtomic("solana", standard)
		if _, err := atomicAmount(most.String()); err != nil {
			t.Fatalf("%s: the admitted maximum %s is refused: %v", standard, most, err)
		}
		if _, err := atomicAmount(new(big.Int).Add(most, big.NewInt(1)).String()); err == nil {
			t.Fatalf("%s: one past the admitted maximum is accepted", standard)
		}
	}
}
