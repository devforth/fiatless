package xrploutbound

import (
	"math/big"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
)

// Admission refuses a payout past ledger.MaxTransferAtomic: the signer carries exactly that many drops.
func TestTheSignerCarriesExactlyTheWireWidthAdmissionAllows(t *testing.T) {
	t.Parallel()
	most := ledger.MaxTransferAtomic("xrpl", "native")
	if _, err := dropsFromAtomic(most.String()); err != nil {
		t.Fatalf("the admitted maximum %s is refused: %v", most, err)
	}
	if _, err := dropsFromAtomic(new(big.Int).Add(most, big.NewInt(1)).String()); err == nil {
		t.Fatal("one past the admitted maximum is accepted")
	}
}
