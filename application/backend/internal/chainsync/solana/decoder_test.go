package solana

import (
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/models"

	"github.com/btcsuite/btcd/address/v2/base58"
	"github.com/google/uuid"
)

var (
	payer      = mustAddress(0x01)
	payee      = mustAddress(0x02)
	lutAccount = mustAddress(0x03)
	usdcMint   = mustAddress(0xaa)
	otherMint  = mustAddress(0xbb)
)

// Mixed-case base58 needs spread bytes; a mostly-zero key is all digits and the case test is vacuous.
func fill(size int, seed byte) []byte {
	raw := make([]byte, size)
	for index := range raw {
		raw[index] = byte(index*7+1) ^ seed
	}
	return raw
}

func mustAddress(seed byte) string   { return base58.Encode(fill(32, seed)) }
func testSignature(seed byte) string { return base58.Encode(fill(64, seed)) }
func testBlockhash(seed byte) string { return base58.Encode(fill(32, seed|0x40)) }

func testDecoder(t *testing.T) (*Decoder, uuid.UUID, uuid.UUID) {
	t.Helper()
	nativeID, mintID := uuid.New(), uuid.New()
	decoder, err := NewDecoder(
		Asset{ChainAssetID: nativeID, Decimals: nativeDecimals},
		map[string]Asset{usdcMint: {ChainAssetID: mintID, Decimals: 6}},
	)
	if err != nil {
		t.Fatalf("new Solana decoder: %v", err)
	}
	return decoder, nativeID, mintID
}

// 1.5 SOL plus a 5000 lamport fee: the payer's -1_500_005_000 delta must decompose into both.
func transfer() Observation {
	return Observation{
		Signature: testSignature(1), BlockHash: testBlockhash(1),
		Slot: 250_000_000, TransactionIndex: 7,
		AccountKeys:  []string{payer, payee},
		PreBalances:  []uint64{3_000_000_000, 0},
		PostBalances: []uint64{1_499_995_000, 1_500_000_000},
		FeeLamports:  5_000,
		Succeeded:    true,
	}
}

func TestDecodeSplitsFeeOutOfTheFeePayersDelta(t *testing.T) {
	decoder, nativeID, _ := testDecoder(t)
	decoded, err := decoder.Decode(transfer())
	if err != nil {
		t.Fatalf("decode transfer: %v", err)
	}
	if len(decoded.Events) != 2 {
		t.Fatalf("events = %d, want lamport deltas + fee", len(decoded.Events))
	}
	if decoded.SenderAddress != payer {
		t.Fatalf("sender = %s, want the fee payer %s", decoded.SenderAddress, payer)
	}
	if decoded.RecipientAddress != nil {
		t.Fatalf("recipient = %v, want none: Solana names no single recipient",
			*decoded.RecipientAddress)
	}
	if !decoded.Succeeded {
		t.Fatal("decoded transaction reports failure")
	}

	lamports := decoded.Events[0]
	if lamports.EventKind != EventKindNativeTransfer || len(lamports.Effects) != 2 {
		t.Fatalf("lamport event = %#v", lamports)
	}
	debit, credit := lamports.Effects[0], lamports.Effects[1]
	if debit.Address != payer || credit.Address != payee {
		t.Fatalf("effect addresses = %s / %s", debit.Address, credit.Address)
	}
	if debit.ChainAssetID != nativeID || credit.ChainAssetID != nativeID {
		t.Fatal("lamport movement used a non-native asset")
	}
	if debit.RawAmount != "-1500000000" || credit.RawAmount != "1500000000" {
		t.Fatalf("raw deltas = %s / %s, want the fee excluded from the payer's",
			debit.RawAmount, credit.RawAmount)
	}
	if debit.Amount.String() != "-1.5" || credit.Amount.String() != "1.5" {
		t.Fatalf("display amounts = %s / %s", debit.Amount.String(), credit.Amount.String())
	}
	if debit.EffectKey != "acct:0" || credit.EffectKey != "acct:1" {
		t.Fatalf("effect keys = %s / %s", debit.EffectKey, credit.EffectKey)
	}

	fee := decoded.Events[1]
	if fee.EventKind != EventKindTransactionFee || len(fee.Effects) != 1 {
		t.Fatalf("fee event = %#v", fee)
	}
	if fee.Effects[0].Kind != models.ChainEffectKindFee ||
		fee.Effects[0].Address != payer || fee.Effects[0].RawAmount != "-5000" {
		t.Fatalf("fee effect = %#v", fee.Effects[0])
	}
	if decoded.RawFee == nil || *decoded.RawFee != "5000" {
		t.Fatalf("transaction fee = %v", decoded.RawFee)
	}

	if total := sumRaw(t, decoded, payer); total != -1_500_005_000 {
		t.Fatalf("payer effects sum to %d, want the on-chain delta -1500005000", total)
	}
}

func TestDecodeFailedTransactionStillChargesItsFee(t *testing.T) {
	decoder, nativeID, _ := testDecoder(t)
	observation := transfer()
	observation.Succeeded = false
	observation.PostBalances = []uint64{2_999_995_000, 0}

	decoded, err := decoder.Decode(observation)
	if err != nil {
		t.Fatalf("decode failed transaction: %v", err)
	}
	if decoded.Succeeded {
		t.Fatal("decoded transaction reports success")
	}
	if len(decoded.Events) != 1 || decoded.Events[0].EventKind != EventKindTransactionFee {
		t.Fatalf("failed transaction events = %#v", decoded.Events)
	}
	effect := decoded.Events[0].Effects[0]
	if effect.ChainAssetID != nativeID || effect.RawAmount != "-5000" {
		t.Fatalf("fee effect = %#v", effect)
	}
	if sumRaw(t, decoded, payer) != -5_000 {
		t.Fatal("a failed transaction moved something other than its fee")
	}
}

func TestDecodeAttributesLookupTableAccounts(t *testing.T) {
	decoder, _, _ := testDecoder(t)
	decoded, err := decoder.Decode(Observation{
		Signature: testSignature(2), BlockHash: testBlockhash(2), Slot: 1,
		AccountKeys:  []string{payer, payee, lutAccount},
		PreBalances:  []uint64{10_000_000, 0, 0},
		PostBalances: []uint64{4_995_000, 2_000_000, 3_000_000},
		FeeLamports:  5_000,
		Succeeded:    true,
	})
	if err != nil {
		t.Fatalf("decode versioned transaction: %v", err)
	}
	effects := decoded.Events[0].Effects
	if len(effects) != 3 {
		t.Fatalf("effects = %d, want one per moved account", len(effects))
	}
	if effects[2].Address != lutAccount || effects[2].RawAmount != "3000000" {
		t.Fatalf("lookup-table account effect = %#v", effects[2])
	}
	if effects[0].RawAmount != "-5000000" {
		t.Fatalf("payer delta = %s, want the fee excluded", effects[0].RawAmount)
	}
}

func TestDecodeSPLTransferCreditsTheOwner(t *testing.T) {
	decoder, _, mintID := testDecoder(t)
	senderOwner, payeeOwner := payer, payee
	decoded, err := decoder.Decode(Observation{
		Signature: testSignature(3), BlockHash: testBlockhash(3), Slot: 2,
		AccountKeys:  []string{payer, lutAccount, payee},
		PreBalances:  []uint64{5_000_000, 0, 0},
		PostBalances: []uint64{4_995_000, 0, 0},
		FeeLamports:  5_000,
		Succeeded:    true,
		PreTokenBalances: []TokenBalance{
			{AccountIndex: 1, Mint: usdcMint, Owner: &senderOwner,
				RawAmount: "1000000", Decimals: 6},
		},
		PostTokenBalances: []TokenBalance{
			{AccountIndex: 1, Mint: usdcMint, Owner: &senderOwner,
				RawAmount: "0", Decimals: 6},
			{AccountIndex: 2, Mint: usdcMint, Owner: &payeeOwner,
				RawAmount: "1000000", Decimals: 6},
		},
	})
	if err != nil {
		t.Fatalf("decode SPL transfer: %v", err)
	}
	if len(decoded.Events) != 2 {
		t.Fatalf("events = %#v, want the SPL transfer and the fee", decoded.Events)
	}
	spl := decoded.Events[0]
	if spl.EventKind != EventKindSPLTransfer || spl.ContractAddress == nil ||
		*spl.ContractAddress != usdcMint {
		t.Fatalf("SPL event = %#v", spl)
	}
	if len(spl.Effects) != 2 {
		t.Fatalf("SPL effects = %#v", spl.Effects)
	}
	if spl.Effects[0].Address != senderOwner || spl.Effects[1].Address != payeeOwner {
		t.Fatalf("SPL effect addresses = %s / %s, want the token account OWNERS",
			spl.Effects[0].Address, spl.Effects[1].Address)
	}
	if spl.Effects[0].ChainAssetID != mintID || spl.Effects[1].ChainAssetID != mintID {
		t.Fatal("SPL transfer did not use the allowlisted mint's asset")
	}
	if spl.Effects[0].Amount.String() != "-1" || spl.Effects[1].Amount.String() != "1" {
		t.Fatalf("SPL display amounts = %s / %s",
			spl.Effects[0].Amount.String(), spl.Effects[1].Amount.String())
	}
}

// SetAuthority hands a token account to a new owner: the old owner loses what it held, the new one gets what is left.
func TestDecodeAnOwnerChangeMovesTheAccountBetweenOwners(t *testing.T) {
	decoder, _, _ := testDecoder(t)
	stranger, customer := payer, payee
	for _, test := range []struct {
		name           string
		before, after  string
		strangerTokens string
		want           []string
	}{
		// The stranger empties the account into its own second account, then hands the empty one over.
		{"emptied then handed over", "100000000", "0", "100000000",
			[]string{"acct:1:pre " + stranger + " -100", "acct:2 " + stranger + " 100"}},
		{"handed over funded", "100000000", "100000000", "0",
			[]string{"acct:1:pre " + stranger + " -100", "acct:1:post " + customer + " 100"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			post := []TokenBalance{
				{AccountIndex: 1, Mint: usdcMint, Owner: &customer, RawAmount: test.after, Decimals: 6},
			}
			if test.strangerTokens != "0" {
				post = append(post, TokenBalance{
					AccountIndex: 2, Mint: usdcMint, Owner: &stranger, RawAmount: test.strangerTokens, Decimals: 6})
			}
			decoded, err := decoder.Decode(Observation{
				Signature: testSignature(5), BlockHash: testBlockhash(5), Slot: 4,
				AccountKeys:  []string{stranger, lutAccount, otherMint},
				PreBalances:  []uint64{5_000_000, 0, 0},
				PostBalances: []uint64{4_995_000, 0, 0},
				FeeLamports:  5_000, Succeeded: true,
				PreTokenBalances: []TokenBalance{
					{AccountIndex: 1, Mint: usdcMint, Owner: &stranger, RawAmount: test.before, Decimals: 6},
				},
				PostTokenBalances: post,
			})
			if err != nil {
				t.Fatalf("decode the owner change: %v", err)
			}
			var got []string
			for _, event := range decoded.Events {
				if event.EventKind != EventKindSPLTransfer {
					continue
				}
				for _, effect := range event.Effects {
					got = append(got, effect.EffectKey+" "+effect.Address+" "+effect.Amount.String())
				}
			}
			if strings.Join(got, "; ") != strings.Join(test.want, "; ") {
				t.Fatalf("SPL effects = %q, want %q", got, test.want)
			}
		})
	}
}

func TestDecodeIgnoresUnallowlistedMints(t *testing.T) {
	decoder, _, _ := testDecoder(t)
	owner := payee
	decoded, err := decoder.Decode(Observation{
		Signature: testSignature(4), BlockHash: testBlockhash(4), Slot: 3,
		AccountKeys:  []string{payer, payee},
		PreBalances:  []uint64{5_000, 0},
		PostBalances: []uint64{0, 0},
		FeeLamports:  5_000,
		Succeeded:    true,
		PostTokenBalances: []TokenBalance{
			{AccountIndex: 1, Mint: otherMint, Owner: &owner,
				RawAmount: "99999999", Decimals: 6},
		},
	})
	if err != nil {
		t.Fatalf("decode unallowlisted mint: %v", err)
	}
	for _, event := range decoded.Events {
		if event.EventKind == EventKindSPLTransfer {
			t.Fatalf("unallowlisted mint produced a canonical event: %#v", event)
		}
	}
}

// Solana's own spelling, base58, as the node and every explorer name them; hex input is one identity with it.
func TestDecodeSpellsIdentifiersInBase58(t *testing.T) {
	decoder, _, _ := testDecoder(t)
	observation := transfer()
	fromBase58, err := decoder.Decode(observation)
	if err != nil {
		t.Fatalf("decode base58 identifiers: %v", err)
	}
	if fromBase58.TxHash != observation.Signature || fromBase58.BlockHash != observation.BlockHash {
		t.Fatalf("identifiers = %s / %s, want the node's base58 %s / %s",
			fromBase58.TxHash, fromBase58.BlockHash, observation.Signature, observation.BlockHash)
	}

	rehashed := transfer()
	rehashed.Signature = strings.ToUpper(hex.EncodeToString(fill(64, 1)))
	rehashed.BlockHash = "0x" + hex.EncodeToString(fill(32, 1|0x40))
	fromHex, err := decoder.Decode(rehashed)
	if err != nil {
		t.Fatalf("decode hex identifiers: %v", err)
	}
	if fromHex.TxHash != fromBase58.TxHash || fromHex.BlockHash != fromBase58.BlockHash {
		t.Fatalf("hex spelling produced a second identity: %s / %s",
			fromHex.TxHash, fromHex.BlockHash)
	}
}

func TestNormalizeAddressDoesNotFoldCase(t *testing.T) {
	normalized, err := NormalizeAddress(payer)
	if err != nil || normalized != payer {
		t.Fatalf("NormalizeAddress(%q) = %q, %v", payer, normalized, err)
	}
	lowered := strings.ToLower(payer)
	if lowered == payer {
		t.Fatalf("test address %q carries no upper-case characters", payer)
	}
	if other, err := NormalizeAddress(lowered); err == nil && other == payer {
		t.Fatal("lower-casing an address produced the same canonical address")
	}
}

func TestTheSystemProgramIsAValidAccountKey(t *testing.T) {
	const systemProgram = "11111111111111111111111111111111"
	normalized, err := NormalizeAddress(base58.Encode(make([]byte, 32)))
	if err != nil {
		t.Fatalf("the System Program was rejected as an address: %v", err)
	}
	if normalized != systemProgram {
		t.Fatalf("System Program normalized to %q, want %q", normalized, systemProgram)
	}
	decoder, _, _ := testDecoder(t)
	observation := transfer()
	observation.AccountKeys = append(observation.AccountKeys, systemProgram)
	observation.PreBalances = append(observation.PreBalances, 1)
	observation.PostBalances = append(observation.PostBalances, 1)

	decoded, decodeErr := decoder.Decode(observation)
	if decodeErr != nil {
		t.Fatalf("a transfer carrying the System Program failed to decode: %v", decodeErr)
	}
	for _, event := range decoded.Events {
		for _, effect := range event.Effects {
			if effect.Address == systemProgram {
				t.Fatal("the System Program was credited or debited")
			}
		}
	}
}

func TestDecodeRejectsInconsistentObservations(t *testing.T) {
	decoder, _, _ := testDecoder(t)
	owner := payee

	for _, test := range []struct {
		name   string
		mutate func(*Observation)
	}{
		{"balances shorter than the account keys", func(o *Observation) {
			o.AccountKeys = []string{payer, payee, lutAccount}
		}},
		{"pre and post balances disagree", func(o *Observation) {
			o.PreBalances = []uint64{1}
		}},
		{"no account keys", func(o *Observation) {
			o.AccountKeys, o.PreBalances, o.PostBalances = nil, nil, nil
		}},
		{"unparsable account key", func(o *Observation) {
			o.AccountKeys = []string{"not-an-address", payee}
		}},
		{"zero signature", func(o *Observation) {
			o.Signature = base58.Encode(make([]byte, 64))
		}},
		{"signature of the wrong length", func(o *Observation) {
			o.Signature = testBlockhash(9)
		}},
		{"zero block hash", func(o *Observation) {
			o.BlockHash = base58.Encode(make([]byte, 32))
		}},
		{"slot beyond persistence range", func(o *Observation) {
			o.Slot = 1 << 63
		}},
		{"allowlisted mint with no owner", func(o *Observation) {
			o.PostTokenBalances = []TokenBalance{
				{AccountIndex: 1, Mint: usdcMint, RawAmount: "5", Decimals: 6},
			}
		}},
		{"allowlisted mint with the wrong scale", func(o *Observation) {
			o.PostTokenBalances = []TokenBalance{
				{AccountIndex: 1, Mint: usdcMint, Owner: &owner, RawAmount: "5", Decimals: 9},
			}
		}},
		{"allowlisted mint with no amount", func(o *Observation) {
			o.PostTokenBalances = []TokenBalance{
				{AccountIndex: 1, Mint: usdcMint, Owner: &owner, RawAmount: "", Decimals: 6},
			}
		}},
		{"one mint reported twice for one account", func(o *Observation) {
			o.PostTokenBalances = []TokenBalance{
				{AccountIndex: 1, Mint: usdcMint, Owner: &owner, RawAmount: "5", Decimals: 6},
				{AccountIndex: 1, Mint: usdcMint, Owner: &owner, RawAmount: "6", Decimals: 6},
			}
		}},
		{"token balance naming an account that does not exist", func(o *Observation) {
			o.PostTokenBalances = []TokenBalance{
				{AccountIndex: 9, Mint: usdcMint, Owner: &owner, RawAmount: "5", Decimals: 6},
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			observation := transfer()
			test.mutate(&observation)
			if _, err := decoder.Decode(observation); err == nil {
				t.Fatal("decoder accepted an inconsistent observation")
			} else if !errors.Is(err, ErrInvalidObservation) {
				t.Fatalf("error = %v, want ErrInvalidObservation", err)
			}
		})
	}
}

func TestNewDecoderRejectsAmbiguousConfiguration(t *testing.T) {
	native := Asset{ChainAssetID: uuid.New(), Decimals: nativeDecimals}
	shared := uuid.New()

	for _, test := range []struct {
		name   string
		native Asset
		mints  map[string]Asset
	}{
		{"missing native asset", Asset{Decimals: nativeDecimals}, nil},
		{"native scale that is not SOL's",
			Asset{ChainAssetID: uuid.New(), Decimals: 6}, nil},
		{"two mints on one chain asset", native, map[string]Asset{
			usdcMint:  {ChainAssetID: shared, Decimals: 6},
			otherMint: {ChainAssetID: shared, Decimals: 6},
		}},
		{"mint sharing the native chain asset", native, map[string]Asset{
			usdcMint: {ChainAssetID: native.ChainAssetID, Decimals: 6},
		}},
		{"unparsable mint", native, map[string]Asset{
			"not-a-mint": {ChainAssetID: uuid.New(), Decimals: 6},
		}},
		{"mint without a chain asset", native, map[string]Asset{
			usdcMint: {Decimals: 6},
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := NewDecoder(test.native, test.mints); !errors.Is(
				err, ErrInvalidConfiguration,
			) {
				t.Fatalf("error = %v, want ErrInvalidConfiguration", err)
			}
		})
	}
}

// Pinned vectors: a base58 library swap must stay byte-identical (raw, no checksum, zeros as '1').
func TestNormalizeSignatureBase58Vectors(t *testing.T) {
	for _, v := range []struct{ name, base58, hex string }{
		{"ascending bytes",
			"2Ana1pUpv2ZbMVkwF5FXapYeBEjdxDatLn7nvJkhgTSXbs59SyZSx866bXirPgj8QQVB57uxHJBG1YFvkRbFj4T",
			"0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f202122232425262728292a2b2c2d2e2f303132333435363738393a3b3c3d3e3f40"},
		{"three leading zero bytes",
			"111niuWGYe9V2JM5dkcoeNbG32X2SXnKw1xYpfzEBb462N2RqWdnPAXhhVeeS7RFeR3KsxwJRwkQ5bERbHp4L",
			"0000000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f202122232425262728292a2b2c2d2e2f303132333435363738393a3b3c3d"},
		{"mixed-case spread",
			"13NyrPjn1ZXB8gM7f4SAbgv6LVjbmMCWWhigwqudF7kEUEwSzkbo2ec1cMtBvdaP9C1iGUuDncsfqjweSqEiqgn",
			"00090e171c252a333841464f545d626b70797e878c959aa3a8b1b6bfc4cdd2dbe0e9eef7fc050a131821262f343d424b50595e676c757a838891969fa4adb2bb"},
	} {
		t.Run(v.name, func(t *testing.T) {
			for _, input := range []string{v.base58, "0x" + v.hex} {
				if got, err := NormalizeSignature(input); err != nil || got != v.base58 {
					t.Fatalf("normalized %q to %q, %v; want %s", input, got, err, v.base58)
				}
			}
		})
	}

	for _, v := range []struct{ name, input string }{
		{"empty", ""},
		{"characters outside the alphabet", "0OIl"},
		{"63 bytes", "GMkH3brNXiNNs1tiFZHu4yZSRrzJwxi5wB9bHFtMinfCXNnR1adh8Vo8NTheK4evneedH4qmvjeqcBBNAefgS"},
		{"65 bytes", "6AC8icZpV3trdTvvR7m7zGrf6BdC6iYZcJ8ygHMtZ9hg4t1JHeeDYJHVhQbj18LwgJfMTBWizvpHFNxtEfYBzeEt"},
	} {
		t.Run(v.name, func(t *testing.T) {
			if got, err := NormalizeSignature(v.input); !errors.Is(err, ErrInvalidObservation) {
				t.Fatalf("%q normalized to %q, error = %v, want ErrInvalidObservation", v.input, got, err)
			}
		})
	}

	// Two leading zero bytes: the '1' prefix must survive normalization.
	const leadingZeros = "11CiMQsCUhqABwwLyCFeX2iPnBZX3s28dUUCBrirhs"
	if got, err := NormalizeAddress(leadingZeros); err != nil || got != leadingZeros {
		t.Fatalf("NormalizeAddress(%q) = %q, %v", leadingZeros, got, err)
	}
}

func sumRaw(t *testing.T, decoded scan.DecodedTransaction, address string) int64 {
	t.Helper()
	total := int64(0)
	for _, event := range decoded.Events {
		for _, effect := range event.Effects {
			if effect.Address != address {
				continue
			}
			value, err := strconv.ParseInt(effect.RawAmount, 10, 64)
			if err != nil {
				t.Fatalf("raw amount %q is not an integer: %v", effect.RawAmount, err)
			}
			total += value
		}
	}
	return total
}
