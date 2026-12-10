package provisioning_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/models"
)

func TestTreasuryAddressesAreCheckedAsDerivationSpellsThem(t *testing.T) {
	// The EIP-55 specification's own vectors, and one of them with a digit changed.
	for address, valid := range map[string]bool{
		"0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed":  true,
		"0x52908400098527886E0F7030069857D2E4169EE7":  true,
		"0x5aaeb6053f3e94c9b9a09f33669435e7ef1beaed":  false,
		"0x6aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed":  false,
		"5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed":    false,
		"0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed ": false,
		"0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeA":    false,
		// What the old checklist statement committed for a launch attack, and the treasuries it meant.
		"0x3a330cD67A0Ea4c68c9B701eE1565F651c551f4A": false,
		"0x2a330cD67A0Ea4c68c9B701eE1565F651c551f4A": true,
		"0x128dd348672455583b21f0e073fe8e2a4ce06687": false,
		"0x128dd348672455583b21f0e073FE8E2a4ce06687": true,
	} {
		if err := provisioning.CheckEVMAddress(address); (err == nil) != valid {
			t.Errorf("CheckEVMAddress(%q) = %v, want valid %t", address, err, valid)
		}
	}
	for address, valid := range map[string]bool{
		tronTreasury:                         true,
		mistypedTronTreasury:                 false,
		"TLa2f6VPqDgRE67v1736s7bJ8Ray5wYjU":  false,
		"1BoatSLRHtKNngkdXEeobR76b53LETtpyT": false,
		"TVtu6nnoSGAGWTzKdeigBfSk9QcT4yzkvG": false,
		"TVtu6nnoSGPGWTzKdeigBfSk9QcT4yzkvG": true,
	} {
		if err := provisioning.CheckTronAddress(address); (err == nil) != valid {
			t.Errorf("CheckTronAddress(%q) = %v, want valid %t", address, err, valid)
		}
	}
}

const (
	tronTreasury = "TLa2f6VPqDgRE67v1736s7bJ8Ray5wYjU7"
	// One character changed, as a hand-typed copy of it would be.
	mistypedTronTreasury = "TLa2f6VPqDgRE67v1736s7bJ8Ray5wYjV7"
)

// No seed derives an address that fails its own checksum, so the drift text's "recreate the api with the seed that
// derives the stored one" would send the operator after a seed that does not exist.
func TestAStoredTronTreasuryThatFailsItsChecksumIsRefusedAsMistyped(t *testing.T) {
	db, blockchainID := networkFixture(t)
	now := time.Now().UTC()
	if err := db.Create(&models.ChainSignerBinding{
		BlockchainID: blockchainID, SignerProfile: "local", DerivationScheme: "bip44", CoinType: 195,
		MainAddress: mistypedTronTreasury, MainDerivationPath: "m/44'/195'/0'/0/0",
		ActivatedAt: now, CreatedBy: "operator typed it", ChangeReason: "mainnet launch treasury", CreatedAt: now,
	}).Error; err != nil {
		t.Fatalf("store the hand-typed binding: %v", err)
	}
	err := provisioning.Seed(context.Background(), db,
		[]provisioning.Network{networkWith(blockchainID, testnetBinding())}, "test-owner")
	if !errors.Is(err, provisioning.ErrSignerAddressMistyped) || errors.Is(err, provisioning.ErrSignerBindingMismatch) {
		t.Fatalf("seed against a mistyped binding = %v, want ErrSignerAddressMistyped and no mismatch", err)
	}
	for _, want := range []string{mistypedTronTreasury, "fails its Base58Check checksum",
		"before this deployment takes any deposit", "recreate the launch database", "its next start binds",
		"never edit the row"} {
		if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(want)) {
			t.Fatalf("refusal %q does not say %q", err, want)
		}
	}
}
