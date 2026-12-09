package evmoutbound

import (
	"math/big"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
)

// Admission refuses a payout past ledger.MaxTransferAtomic: the builder carries exactly that much, native and ERC-20.
func TestTheBuilderCarriesExactlyTheWireWidthAdmissionAllows(t *testing.T) {
	t.Parallel()
	for _, chain := range []string{"ethereum", "bsc", "evm-8453"} {
		for _, standard := range []string{"native", "evm_erc20"} {
			most := ledger.MaxTransferAtomic(chain, standard)
			if err := positiveUint256("atomic amount", most); err != nil {
				t.Fatalf("%s %s: the admitted maximum %s is refused: %v", chain, standard, most, err)
			}
			if err := positiveUint256("atomic amount", new(big.Int).Add(most, big.NewInt(1))); err == nil {
				t.Fatalf("%s %s: one past the admitted maximum is accepted", chain, standard)
			}
		}
	}
}
