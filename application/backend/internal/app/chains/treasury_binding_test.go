package chains

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainids"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/wallet"
)

// A hand-typed EVM address that fails EIP-55 is no other seed's treasury: the drift text's next step does not exist.
func TestABuiltinBindingThatFailsItsChecksumIsRefusedAsMistyped(t *testing.T) {
	t.Parallel()
	ethereum := chainids.GetEthereumBlockchainID(models.EthereumMainnet)
	address, path := deriveBuiltinBindingIdentity(t, ethereum, "")
	digit := byte('1')
	if address[2] == digit {
		digit = '2'
	}
	for mistake, stored := range map[string]string{
		"a digit changed": address[:2] + string(digit) + address[3:],
		"lower case":      strings.ToLower(address),
	} {
		t.Run(mistake, func(t *testing.T) {
			if provisioning.CheckEVMAddress(stored) == nil {
				t.Fatalf("%q passes EIP-55; the fixture no longer reproduces a typo", stored)
			}
			db := testutil.NewPostgresDB(t)
			seedBuiltinBindingNetworks(t, db)
			now := time.Now().UTC()
			if err := db.Create(&models.ChainSignerBinding{
				BlockchainID: ethereum, SignerProfile: ethereumEnvSignerProfile, DerivationScheme: "bip44",
				CoinType: int64(wallet.EthereumCoinType), MainAddress: stored, MainDerivationPath: path,
				ActivatedAt: now, CreatedBy: "operator typed it", ChangeReason: "mainnet launch treasury", CreatedAt: now,
			}).Error; err != nil {
				t.Fatalf("store the hand-typed binding: %v", err)
			}
			err := admitBuiltinEVMSignerBinding(context.Background(), db, ethereum, ethereumEnvSignerProfile, address,
				path)
			var halt *provisioning.TreasuryHalt
			if !errors.Is(err, provisioning.ErrSignerAddressMistyped) || !errors.As(err, &halt) || halt.Bound != stored {
				t.Fatalf("admission against %q = %v, want a halt for ErrSignerAddressMistyped", stored, err)
			}
			for _, want := range []string{stored, "fails its EIP-55 checksum", "no seed derives it",
				"recreate the launch database", "its next start binds", "never edit the row"} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("refusal %q does not say %q", err, want)
				}
			}
			if strings.Contains(err.Error(), "seed and passphrase that derive it") {
				t.Fatalf("refusal %q sends the operator after a seed that does not exist", err)
			}
		})
	}
}
