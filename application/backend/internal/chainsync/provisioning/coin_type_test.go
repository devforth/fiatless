package provisioning

import (
	"errors"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/models"

	"github.com/google/uuid"
)

// A stored coin type past 32 bits is not Tron's: 195+2^32 wrapped to 195 would call any drift a mistyped Tron address.
func TestAStoredCoinTypePast32BitsIsNotTron(t *testing.T) {
	configured := SignerBinding{Profile: "local", DerivationScheme: "bip44", CoinType: 195,
		MainAddress: "TLa2f6VPqDgRE67v1736s7bJ8Ray5wYjU7", MainDerivationPath: "m/44'/195'/0'/0/0"}
	for coinType, want := range map[int64]error{195: ErrSignerAddressMistyped, 195 + 1<<32: ErrSignerBindingMismatch} {
		stored := models.ChainSignerBinding{SignerProfile: "local", DerivationScheme: "bip44", CoinType: coinType,
			MainAddress: "not a Tron address", MainDerivationPath: "m/44'/195'/0'/0/0"}
		if err := verifySignerBinding(stored, configured, uuid.New()); !errors.Is(err, want) {
			t.Errorf("stored coin type %d: %v, want %v", coinType, err, want)
		}
	}
}
