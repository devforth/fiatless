package solanaoutbound

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"strings"
	"testing"

	bin "github.com/gagliardetto/binary"
	solanago "github.com/gagliardetto/solana-go"
	associatedtokenaccount "github.com/gagliardetto/solana-go/programs/associated-token-account"
	"github.com/gagliardetto/solana-go/programs/system"
	"github.com/gagliardetto/solana-go/programs/token"
)

// The two on-chain instruction discriminators this lane emits. They are written
// as literals because they are the wire protocol: reading them back out of the
// same constructor that produced them would make the assertion circular, which
// is exactly how the first attempt's "crash proof" managed to prove nothing.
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

// decodedSweep is what an independent reader can see in the broadcast bytes.
type decodedSweep struct {
	transaction *solanago.Transaction
	message     []byte
}

// decodeSweep parses the wire bytes back into a transaction, WITHOUT reference
// to the plan or the builder.
//
// This is the whole point of this file. Two mutations of the first attempt's
// builder passed its entire suite -- doubling the SPL amount, and swapping the
// source and destination token accounts -- because nothing ever decoded the
// instruction it built. A test that re-derives the expected transaction with the
// same code that produced it cannot catch a builder bug; it can only catch a
// serialiser bug.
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

// instructionFor finds the single instruction addressed to one program, and
// resolves its account indexes to real pubkeys.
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

// TestANativeSweepMovesTheStatedLamportsFromSourceToTreasury decodes the money.
func TestANativeSweepMovesTheStatedLamportsFromSourceToTreasury(t *testing.T) {
	treasury, source := newSweepKey(t), newSweepKey(t)
	signed, err := BuildSignedSweep(treasury, source, SweepPlan{
		Treasury: treasury.Address(), Source: source.Address(),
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
	// THE AMOUNT, read out of the bytes that will be broadcast.
	if amount := binary.LittleEndian.Uint64(data[4:12]); amount != solanaSweepLamports {
		t.Fatalf("the transaction moves %d lamports, the plan says %d",
			amount, solanaSweepLamports)
	}
	// THE DIRECTION. System transfer names funding account first, recipient
	// second. Backwards, this would pay the deposit wallet out of the treasury.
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

// TestAnSPLSweepMovesTheStatedTokensBetweenTheDerivedAccounts is the one the
// first attempt could not have passed.
//
// An SPL instruction names ACCOUNTS, not owners. A swapped pair sends the right
// token, in the right amount, to the wrong holder -- and every assertion about
// the OWNER addresses still passes, because the owners never appear in the
// transfer instruction at all.
func TestAnSPLSweepMovesTheStatedTokensBetweenTheDerivedAccounts(t *testing.T) {
	treasury, source := newSweepKey(t), newSweepKey(t)
	mint := solanago.NewWallet().PublicKey().String()

	signed, err := BuildSignedSweep(treasury, source, SweepPlan{
		Treasury: treasury.Address(), Source: source.Address(),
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
	// The same constant the sweep schema's calldata length is written against.
	// ck_evm_sweep_erc20_plan_legs_kind_shape admits 10 or 68 bytes for a token
	// leg, so a different SPL encoding here would make every Solana token plan
	// fail its INSERT with a constraint name and no explanation.
	if len(data) != SPLTransferInstructionDataLength {
		t.Fatalf("a TransferChecked is %d bytes of data, got %d",
			SPLTransferInstructionDataLength, len(data))
	}
	if data[0] != tokenTransferCheckedOpcode {
		t.Fatalf("the instruction is token opcode %d, not TransferChecked (%d)",
			data[0], tokenTransferCheckedOpcode)
	}
	// THE AMOUNT.
	if amount := binary.LittleEndian.Uint64(data[1:9]); amount != solanaSweepTokenAmount {
		t.Fatalf("the transaction moves %d token units, the plan says %d",
			amount, solanaSweepTokenAmount)
	}
	// THE SCALE. TransferChecked makes the cluster re-derive this from the mint
	// and refuse a mismatch, so a wrong value here is a transaction that fails on
	// chain rather than one that moves the wrong amount -- but it still costs the
	// window and the fee.
	if data[9] != solanaSweepMintDecimals {
		t.Fatalf("the transaction declares %d decimals, the mint has %d",
			data[9], solanaSweepMintDecimals)
	}

	// THE ACCOUNTS, derived here independently of the builder.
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

	// The treasury's token account is created in the same transaction, so a mint
	// this treasury has never held before does not need a separate provisioning
	// step. Idempotent: an account that appeared between planning and inclusion
	// is a no-op rather than a failure that wastes the whole blockhash window.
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

// assertSweepIsPaidByTheTreasury proves the no-funding-leg design in the bytes:
// the fee payer is the treasury, the deposit wallet still authorises, and both
// signatures verify against the message actually serialised.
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
	// Account key zero IS the fee payer on Solana. That is what makes the whole
	// design work: the treasury pays for a transfer it does not authorise.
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

// assertSweepIdentity checks the two facts the durable evidence is keyed on.
func assertSweepIdentity(
	t *testing.T, signed SignedSweep, decoded decodedSweep, treasury, source *KeySigner,
) {
	t.Helper()
	// The identity must be the FIRST signature in this deployment's one 0x-hex
	// spelling. Base58 -- which is how the RPC reports it -- would be a second
	// spelling of one identity, and a sweep stored that way could never join the
	// chain_transactions row for the transaction it actually sent.
	want := "0x" + strings.ToLower(hexOf(decoded.transaction.Signatures[0][:]))
	if signed.TxHash() != want {
		t.Fatalf("the recorded identity is %q, want %q", signed.TxHash(), want)
	}
	if len(signed.TxHash()) != 130 {
		t.Fatalf("a Solana identity is 0x plus 128 hex characters, got %d",
			len(signed.TxHash()))
	}

	identity := signed.ProtocolIdentity()
	// from_address is the AUTHORITY. The signed-intent trigger compares it to the
	// address the lane allocated, and the lane allocates against the wallet the
	// money leaves -- so a fee payer here would make every Solana sweep fail its
	// own custody check.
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

// TestASweepRefusesWhatItCannotHonour covers the refusals that keep a bad plan
// from ever reaching a key.
func TestASweepRefusesWhatItCannotHonour(t *testing.T) {
	treasury, source := newSweepKey(t), newSweepKey(t)
	valid := SweepPlan{
		Treasury: treasury.Address(), Source: source.Address(),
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

// TestASweepRefusesASignerThatSignsSomethingElse proves the builder verifies
// what it is handed.
//
// A signer returning bytes for a different message would otherwise produce a
// transaction the cluster rejects on arrival, after the plan, the fee hold and
// the blockhash window have all been spent, with an error naming nothing.
func TestASweepRefusesASignerThatSignsSomethingElse(t *testing.T) {
	treasury, source := newSweepKey(t), newSweepKey(t)
	_, err := BuildSignedSweep(treasury, wrongMessageSigner{source}, SweepPlan{
		Treasury: treasury.Address(), Source: source.Address(),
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

func hexOf(raw []byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, 0, len(raw)*2)
	for _, b := range raw {
		out = append(out, digits[b>>4], digits[b&0x0f])
	}
	return string(out)
}
