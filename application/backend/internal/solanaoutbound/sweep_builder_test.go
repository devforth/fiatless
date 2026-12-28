package solanaoutbound

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainhash"

	bin "github.com/gagliardetto/binary"
	solanago "github.com/gagliardetto/solana-go"
	associatedtokenaccount "github.com/gagliardetto/solana-go/programs/associated-token-account"
	"github.com/gagliardetto/solana-go/programs/system"
	"github.com/gagliardetto/solana-go/programs/token"
)

// Literal wire discriminators: reading them from the same constructor would be circular.
const (
	systemTransferDiscriminator uint32 = 2
	tokenTransferCheckedOpcode  byte   = 12
	solanaSweepBlockhash               = "9zJmoUiPmSGKdM8Wq8FHKTLDGm5wdPPFnBmzfnH2K9c1"
	solanaSweepLastValidHeight  uint64 = 250_000_000
	solanaSweepLamports         uint64 = 4_242_424_242
	solanaSweepTokenAmount      uint64 = 2_500_000
	solanaSweepMintDecimals     uint8  = 6
	solanaSweepSignatureCount          = 2
)

func newSweepKey(t *testing.T) *KeySigner {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate a Solana key: %v", err)
	}
	signer, err := NewKeySigner(&private)
	if err != nil {
		t.Fatalf("wrap the Solana key: %v", err)
	}
	return signer
}

type decodedSweep struct {
	transaction *solanago.Transaction
	message     []byte
}

// Decodes without the plan or the builder: re-deriving with the builder's code catches nothing.
func decodeSweep(t *testing.T, signed SignedSweep) decodedSweep {
	t.Helper()
	transaction, err := solanago.TransactionFromDecoder(
		bin.NewBinDecoder(signed.WireBytes()))
	if err != nil {
		t.Fatalf("the broadcast bytes do not decode as a Solana transaction: %v", err)
	}
	message, err := transaction.Message.MarshalBinary()
	if err != nil {
		t.Fatalf("re-serialise the decoded message: %v", err)
	}
	return decodedSweep{transaction: transaction, message: message}
}

func (d decodedSweep) instructionFor(
	t *testing.T, program solanago.PublicKey,
) (data []byte, accounts []solanago.PublicKey) {
	t.Helper()
	found := 0
	for _, instruction := range d.transaction.Message.Instructions {
		programID, err := d.transaction.Message.Program(instruction.ProgramIDIndex)
		if err != nil {
			t.Fatalf("resolve the program of an instruction: %v", err)
		}
		if !programID.Equals(program) {
			continue
		}
		found++
		data = append([]byte(nil), instruction.Data...)
		accounts = nil
		for _, index := range instruction.Accounts {
			if int(index) >= len(d.transaction.Message.AccountKeys) {
				t.Fatalf("instruction names account index %d of %d",
					index, len(d.transaction.Message.AccountKeys))
			}
			accounts = append(accounts, d.transaction.Message.AccountKeys[index])
		}
	}
	if found != 1 {
		t.Fatalf("found %d instructions for program %s, want exactly 1", found, program)
	}
	return data, accounts
}

func TestANativeSweepMovesTheStatedLamportsFromSourceToTreasury(t *testing.T) {
	treasury, source := newSweepKey(t), newSweepKey(t)
	signed, err := BuildSignedSweep(treasury, source, SweepPlan{
		Treasury: treasury.Address(), Source: source.Address(), Destination: treasury.Address(),
		Amount:               solanaSweepLamports,
		Blockhash:            solanaSweepBlockhash,
		LastValidBlockHeight: solanaSweepLastValidHeight,
	})
	if err != nil {
		t.Fatalf("build a native consolidation: %v", err)
	}
	decoded := decodeSweep(t, signed)

	data, accounts := decoded.instructionFor(t, system.ProgramID)
	if len(data) != 12 {
		t.Fatalf("a system transfer is 12 bytes of data, got %d", len(data))
	}
	if opcode := binary.LittleEndian.Uint32(data[:4]); opcode != systemTransferDiscriminator {
		t.Fatalf("the instruction is system opcode %d, not Transfer (%d)",
			opcode, systemTransferDiscriminator)
	}
	if amount := binary.LittleEndian.Uint64(data[4:12]); amount != solanaSweepLamports {
		t.Fatalf("the transaction moves %d lamports, the plan says %d",
			amount, solanaSweepLamports)
	}
	// A system transfer names the funding account first, then the recipient.
	if len(accounts) != 2 {
		t.Fatalf("a system transfer names 2 accounts, got %d", len(accounts))
	}
	if accounts[0].String() != source.Address() {
		t.Fatalf("the lamports leave %s, want the deposit wallet %s",
			accounts[0], source.Address())
	}
	if accounts[1].String() != treasury.Address() {
		t.Fatalf("the lamports arrive at %s, want the treasury %s",
			accounts[1], treasury.Address())
	}
	assertSweepIsPaidByTheTreasury(t, decoded, treasury, source)
	assertSweepIdentity(t, signed, decoded, treasury, source)
}

func TestAnSPLSweepMovesTheStatedTokensBetweenTheDerivedAccounts(t *testing.T) {
	treasury, source := newSweepKey(t), newSweepKey(t)
	mint := solanago.NewWallet().PublicKey().String()

	signed, err := BuildSignedSweep(treasury, source, SweepPlan{
		Treasury: treasury.Address(), Source: source.Address(), Destination: treasury.Address(),
		Amount:               solanaSweepTokenAmount,
		Blockhash:            solanaSweepBlockhash,
		LastValidBlockHeight: solanaSweepLastValidHeight,
		Mint:                 mint,
		Decimals:             solanaSweepMintDecimals,
	})
	if err != nil {
		t.Fatalf("build an SPL consolidation: %v", err)
	}
	decoded := decodeSweep(t, signed)

	data, accounts := decoded.instructionFor(t, token.ProgramID)
	if len(data) != SPLTransferInstructionDataLength {
		t.Fatalf("a TransferChecked is %d bytes of data, got %d",
			SPLTransferInstructionDataLength, len(data))
	}
	if data[0] != tokenTransferCheckedOpcode {
		t.Fatalf("the instruction is token opcode %d, not TransferChecked (%d)",
			data[0], tokenTransferCheckedOpcode)
	}
	if amount := binary.LittleEndian.Uint64(data[1:9]); amount != solanaSweepTokenAmount {
		t.Fatalf("the transaction moves %d token units, the plan says %d",
			amount, solanaSweepTokenAmount)
	}
	if data[9] != solanaSweepMintDecimals {
		t.Fatalf("the transaction declares %d decimals, the mint has %d",
			data[9], solanaSweepMintDecimals)
	}

	sourceAccount := mustDeriveTokenAccount(t, source.Address(), mint)
	treasuryAccount := mustDeriveTokenAccount(t, treasury.Address(), mint)
	if sourceAccount == treasuryAccount {
		t.Fatal("the fixture derived one token account for both owners; it could not " +
			"tell a swap from a correct transfer")
	}
	if len(accounts) != 4 {
		t.Fatalf("a TransferChecked names 4 accounts, got %d", len(accounts))
	}
	for index, want := range []struct {
		role    string
		address string
	}{
		{"the source token account", sourceAccount},
		{"the mint", mint},
		{"the destination token account", treasuryAccount},
		{"the transfer authority", source.Address()},
	} {
		if accounts[index].String() != want.address {
			t.Errorf("account %d is %s, want %s (%s)",
				index, accounts[index], want.address, want.role)
		}
	}

	createData, createAccounts := decoded.instructionFor(
		t, associatedtokenaccount.ProgramID)
	if len(createData) != 1 || createData[0] != 1 {
		t.Fatalf("the associated-token instruction is %v, want CreateIdempotent ([1])",
			createData)
	}
	if len(createAccounts) < 3 {
		t.Fatalf("the create instruction names %d accounts", len(createAccounts))
	}
	if createAccounts[0].String() != treasury.Address() {
		t.Errorf("the token account's rent is paid by %s, want the treasury %s",
			createAccounts[0], treasury.Address())
	}
	if createAccounts[1].String() != treasuryAccount {
		t.Errorf("the created account is %s, want the treasury's %s",
			createAccounts[1], treasuryAccount)
	}

	assertSweepIsPaidByTheTreasury(t, decoded, treasury, source)
	assertSweepIdentity(t, signed, decoded, treasury, source)
}

func assertSweepIsPaidByTheTreasury(
	t *testing.T, decoded decodedSweep, treasury, source *KeySigner,
) {
	t.Helper()
	if got := int(decoded.transaction.Message.Header.NumRequiredSignatures); got != solanaSweepSignatureCount {
		t.Fatalf("the transaction requires %d signatures, want %d",
			got, solanaSweepSignatureCount)
	}
	if len(decoded.transaction.Signatures) != solanaSweepSignatureCount {
		t.Fatalf("the transaction carries %d signatures, want %d",
			len(decoded.transaction.Signatures), solanaSweepSignatureCount)
	}
	if decoded.transaction.Message.AccountKeys[0].String() != treasury.Address() {
		t.Fatalf("the fee payer is %s, want the treasury %s",
			decoded.transaction.Message.AccountKeys[0], treasury.Address())
	}
	signers := map[string]bool{}
	for index, signature := range decoded.transaction.Signatures {
		account := decoded.transaction.Message.AccountKeys[index]
		if !signature.Verify(account, decoded.message) {
			t.Fatalf("signature %d does not verify against %s", index, account)
		}
		signers[account.String()] = true
	}
	if !signers[treasury.Address()] {
		t.Error("the treasury did not sign; nobody is paying for this transaction")
	}
	if !signers[source.Address()] {
		t.Error("the deposit wallet did not sign; nothing authorised the debit")
	}
}

func assertSweepIdentity(
	t *testing.T, signed SignedSweep, decoded decodedSweep, treasury, source *KeySigner,
) {
	t.Helper()
	want := decoded.transaction.Signatures[0].String()
	if signed.TxHash() != want {
		t.Fatalf("the recorded identity is %q, want %q", signed.TxHash(), want)
	}
	if !chainhash.ValidTransaction(chainhash.Solana, signed.TxHash()) {
		t.Fatalf("a Solana identity is its first signature in base58, got %q", signed.TxHash())
	}

	identity := signed.ProtocolIdentity()
	if identity["from_address"] != source.Address() {
		t.Errorf("protocol identity from_address is %v, want the deposit wallet %s",
			identity["from_address"], source.Address())
	}
	if identity["fee_payer"] != treasury.Address() {
		t.Errorf("protocol identity fee_payer is %v, want the treasury %s",
			identity["fee_payer"], treasury.Address())
	}
	if identity["recent_blockhash"] != solanaSweepBlockhash {
		t.Errorf("protocol identity blockhash is %v", identity["recent_blockhash"])
	}
	if identity["last_valid_block_height"] != solanaSweepLastValidHeight {
		t.Errorf("protocol identity last_valid_block_height is %v, want %d",
			identity["last_valid_block_height"], solanaSweepLastValidHeight)
	}
	if decoded.transaction.Message.RecentBlockhash.String() != solanaSweepBlockhash {
		t.Errorf("the transaction commits to blockhash %s, the evidence says %s",
			decoded.transaction.Message.RecentBlockhash, solanaSweepBlockhash)
	}
}

func TestASweepRefusesWhatItCannotHonour(t *testing.T) {
	treasury, source := newSweepKey(t), newSweepKey(t)
	valid := SweepPlan{
		Treasury: treasury.Address(), Source: source.Address(), Destination: treasury.Address(),
		Amount:               solanaSweepLamports,
		Blockhash:            solanaSweepBlockhash,
		LastValidBlockHeight: solanaSweepLastValidHeight,
	}

	for name, mutate := range map[string]func(SweepPlan) SweepPlan{
		"a plan whose treasury is not the treasury key": func(p SweepPlan) SweepPlan {
			p.Treasury = solanago.NewWallet().PublicKey().String()
			return p
		},
		"a plan whose source is not the source key": func(p SweepPlan) SweepPlan {
			p.Source = solanago.NewWallet().PublicKey().String()
			return p
		},
		"a sweep from an address to itself": func(p SweepPlan) SweepPlan {
			p.Source = p.Treasury
			return p
		},
		"a zero amount": func(p SweepPlan) SweepPlan { p.Amount = 0; return p },
		"an unpinned expiry": func(p SweepPlan) SweepPlan {
			p.LastValidBlockHeight = 0
			return p
		},
		"an unusable blockhash": func(p SweepPlan) SweepPlan {
			p.Blockhash = "not-a-blockhash"
			return p
		},
		"no destination":   func(p SweepPlan) SweepPlan { p.Destination = ""; return p },
		"an unusable mint": func(p SweepPlan) SweepPlan { p.Mint = "not-a-mint"; return p },
	} {
		if _, err := BuildSignedSweep(treasury, source, mutate(valid)); err == nil {
			t.Errorf("%s was signed", name)
		}
	}

	if _, err := BuildSignedSweep(nil, source, valid); err == nil {
		t.Error("a consolidation was built with no treasury signer")
	}
	if _, err := BuildSignedSweep(treasury, nil, valid); err == nil {
		t.Error("a consolidation was built with no source signer")
	}
}

func TestASweepRefusesASignerThatSignsSomethingElse(t *testing.T) {
	treasury, source := newSweepKey(t), newSweepKey(t)
	_, err := BuildSignedSweep(treasury, wrongMessageSigner{source}, SweepPlan{
		Treasury: treasury.Address(), Source: source.Address(), Destination: treasury.Address(),
		Amount:               solanaSweepLamports,
		Blockhash:            solanaSweepBlockhash,
		LastValidBlockHeight: solanaSweepLastValidHeight,
	})
	if err == nil {
		t.Fatal("a consolidation was built from a signature over other bytes")
	}
	if !strings.Contains(err.Error(), "does not verify") {
		t.Fatalf("refused for an unrelated reason: %v", err)
	}
}

type wrongMessageSigner struct{ inner *KeySigner }

func (s wrongMessageSigner) Address() string { return s.inner.Address() }

func (s wrongMessageSigner) SignMessage([]byte) ([]byte, error) {
	return s.inner.SignMessage([]byte("a message this transaction is not"))
}

func mustDeriveTokenAccount(t *testing.T, owner, mint string) string {
	t.Helper()
	account, err := AssociatedTokenAccount(owner, mint)
	if err != nil {
		t.Fatalf("derive the token account of %s for %s: %v", owner, mint, err)
	}
	return account
}
