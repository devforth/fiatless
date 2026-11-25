package evmsweep

import (
	"testing"

	"github.com/google/uuid"
)

// tronSigningIdentityFixture is the valid identity readExecutionCustody yields for a Tron deposit at index 1.
func tronSigningIdentityFixture() SourceSignerIdentity {
	return SourceSignerIdentity{
		Role:            SignerRoleDepositWallet,
		BlockchainID:    uuid.New(),
		EVMSweepItemID:  uuid.New(),
		DepositWalletID: uuid.New(),
		WalletID:        uuid.New(),
		WalletMetaID:    uuid.New(),
		// Tron carries no EIP-155 fence; the pairing check refuses a row that claims one.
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

func TestASigningIdentityIsValidatedAgainstItsOwnFamily(t *testing.T) {
	t.Parallel()
	if !validSourceSignerIdentity(TronProfile, tronSigningIdentityFixture()) {
		t.Fatal("a well-formed Tron signing identity was refused")
	}
	if !validSourceSignerIdentity(EIP155Profile, evmSigningIdentityFixture()) {
		t.Fatal("a well-formed EVM signing identity was refused")
	}

	// Either the address shape or the replay fence alone must be enough to refuse.
	if validSourceSignerIdentity(EIP155Profile, tronSigningIdentityFixture()) {
		t.Fatal("a Tron identity passed as an EVM one")
	}
	if validSourceSignerIdentity(TronProfile, evmSigningIdentityFixture()) {
		t.Fatal("an EVM identity passed as a Tron one")
	}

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

	// base58check is case-significant: a lowercased address is a different string no ledger row equals.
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
