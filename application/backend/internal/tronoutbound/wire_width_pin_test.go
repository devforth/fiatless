package tronoutbound

import (
	"math/big"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
)

// Admission refuses a payout past ledger.MaxTransferAtomic: the builder carries exactly that much, native and TRC-20.
func TestTheBuilderCarriesExactlyTheWireWidthAdmissionAllows(t *testing.T) {
	t.Parallel()
	signer := newLocalSigner(t)
	contract := testAddress(t, 0x33)
	for standard, request := range map[string]Request{"native": baseRequest(t, signer), "tron_trc20": func() Request {
		token := baseRequest(t, signer)
		token.Contract, token.FeeLimitSun = &contract, 15_000_000
		return token
	}()} {
		most := ledger.MaxTransferAtomic("tron", standard)
		request.AmountSun = most
		if _, err := validate(signer, request); err != nil {
			t.Fatalf("%s: the admitted maximum %s is refused: %v", standard, most, err)
		}
		request.AmountSun = new(big.Int).Add(most, big.NewInt(1))
		if _, err := validate(signer, request); err == nil {
			t.Fatalf("%s: one past the admitted maximum is accepted", standard)
		}
	}
}
