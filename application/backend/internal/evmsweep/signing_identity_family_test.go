package evmsweep

import (
	"testing"

	"github.com/google/uuid"
)

// tronSigningIdentityFixture is a complete, VALID Tron custody identity: the
// exact shape readExecutionCustody produces for a Tron deposit wallet at index 1.
func tronSigningIdentityFixture() SourceSignerIdentity {
	return SourceSignerIdentity{
		Role:            SignerRoleDepositWallet,
		ProjectID:       uuid.New(),
		BlockchainID:    uuid.New(),
		EVMSweepItemID:  uuid.New(),
		DepositWalletID: uuid.New(),
		WalletID:        uuid.New(),
		WalletMetaID:    uuid.New(),
		// Zero, and correctly so: Tron carries no EIP-155 replay fence, and
		// assert_sweep_chain_identity_pairing refuses a row that claims one.
		EIP155ChainID:  0,
		CoinType:       TronProfile.CoinType,
		WalletIndex:    1,
		DerivationPath: "m/44'/195'/0'/0/1",
		SourceAddress:  tronNodeTestAddress,
	}
}

func evmSigningIdentityFixture() SourceSignerIdentity {
	return SourceSignerIdentity{
		Role:            SignerRoleDepositWallet,
		ProjectID:       uuid.New(),
		BlockchainID:    uuid.New(),
		EVMSweepItemID:  uuid.New(),
		DepositWalletID: uuid.New(),
		WalletID:        uuid.New(),
		WalletMetaID:    uuid.New(),
		EIP155ChainID:   8453,
		CoinType:        EIP155Profile.CoinType,
		WalletIndex:     1,
		DerivationPath:  "m/44'/60'/0'/0/1",
		SourceAddress:   "0x1111111111111111111111111111111111111111",
	}
}

// TestASigningIdentityIsValidatedAgainstItsOwnFamily is the guard on the defect
// that made the whole Tron sweep lane inert.
//
// validSourceSignerIdentity demanded `EIP155ChainID > 0` and a lowercase 0x
// address. Every Tron identity fails both by construction, so PrepareTronSigned
// Attempt refused every leg — after the reservation had already frozen a fee hold
// and spent two node round trips. The lane queued sessions, enrolled wallets,
// planned, reserved, and then swept nothing, on every tick, forever, reporting an
// ordinary worker error that is indistinguishable from a node hiccup.
func TestASigningIdentityIsValidatedAgainstItsOwnFamily(t *testing.T) {
	if !validSourceSignerIdentity(TronProfile, tronSigningIdentityFixture()) {
		t.Fatal("a well-formed Tron signing identity was refused")
	}
	if !validSourceSignerIdentity(EIP155Profile, evmSigningIdentityFixture()) {
		t.Fatal("a well-formed EVM signing identity was refused")
	}

	// The families are not interchangeable, in either direction. Each identity is
	// refused against the other's profile — the address shape and the replay
	// fence are both wrong, and either alone must be enough.
	if validSourceSignerIdentity(EIP155Profile, tronSigningIdentityFixture()) {
		t.Fatal("a Tron identity passed as an EVM one")
	}
	if validSourceSignerIdentity(TronProfile, evmSigningIdentityFixture()) {
		t.Fatal("an EVM identity passed as a Tron one")
	}

	// The EVM rules are unchanged by the widening, which is the half that had no
	// symptom to report if it broke: a missing replay fence, a checksummed
	// (non-canonical) address, and the burn address are all still refused.
	noFence := evmSigningIdentityFixture()
	noFence.EIP155ChainID = 0
	if validSourceSignerIdentity(EIP155Profile, noFence) {
		t.Fatal("an EVM identity with no replay fence was accepted")
	}
	mixedCase := evmSigningIdentityFixture()
	mixedCase.SourceAddress = "0x1111111111111111111111111111111111111111"[:20] +
		"AAAAAAAAAAAAAAAAAAAAAA"
	if validSourceSignerIdentity(EIP155Profile, mixedCase) {
		t.Fatal("an EVM identity with a non-canonical address was accepted")
	}
	burn := evmSigningIdentityFixture()
	burn.SourceAddress = EIP155Profile.BurnAddress
	if validSourceSignerIdentity(EIP155Profile, burn) {
		t.Fatal("the EVM burn address was accepted as a signing source")
	}

	// And Tron gains no slack from being family-aware. A fence it must not carry,
	// a folded address (base58check is case-significant, so the lowercase form is
	// a DIFFERENT string that no ledger row can equal), and a derivation path that
	// disagrees with the index are all refused.
	fenced := tronSigningIdentityFixture()
	fenced.EIP155ChainID = 1
	if validSourceSignerIdentity(TronProfile, fenced) {
		t.Fatal("a Tron identity claiming an EIP-155 replay fence was accepted")
	}
	folded := tronSigningIdentityFixture()
	folded.SourceAddress = "tr7nhqjekqxgtci8q8zy4pl8otszgjlj6t"
	if validSourceSignerIdentity(TronProfile, folded) {
		t.Fatal("a case-folded Tron address was accepted")
	}
	misPathed := tronSigningIdentityFixture()
	misPathed.DerivationPath = "m/44'/195'/0'/0/2"
	if validSourceSignerIdentity(TronProfile, misPathed) {
		t.Fatal("a Tron identity whose path disagrees with its index was accepted")
	}
}
