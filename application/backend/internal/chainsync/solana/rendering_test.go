package solana

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan/scantest"

	solanago "github.com/gagliardetto/solana-go"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/google/uuid"
)

const sampleSlot = 467234496

// Mainnet slot 467234496 as the node answered json accounts, cut to seven transactions of every version.
func mainnetSample(t *testing.T) *solanarpc.GetBlockResult {
	t.Helper()
	raw, err := os.ReadFile("testdata/mainnet-467234496-accounts.json")
	if err != nil {
		t.Fatal(err)
	}
	var block solanarpc.GetBlockResult
	if err := json.Unmarshal(raw, &block); err != nil {
		t.Fatalf("decode the sample block: %v", err)
	}
	return &block
}

// A loaded account's lamports and a loaded token account's USDC land where the node's balances put them.
func TestRealTransactionsOfEveryVersionAreReadInTheValidatorsKeyOrder(t *testing.T) {
	source := testSource(t, &fakeRPC{
		slot: sampleSlot, blocks: map[uint64]*solanarpc.GetBlockResult{sampleSlot: mainnetSample(t)},
		newestTransactionVersion: 1,
	})
	envelope, err := scantest.Collect(context.Background(), source, sampleSlot)
	if err != nil {
		t.Fatalf("read the mainnet sample: %v", err)
	}
	if len(envelope.Observations) != 7 {
		t.Fatalf("observations = %d, want all 7 transactions", len(envelope.Observations))
	}
	native, usdc := uuid.New(), uuid.New()
	decoder, err := NewDecoder(Asset{ChainAssetID: native, Decimals: 9}, map[string]Asset{
		"EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v": {ChainAssetID: usdc, Decimals: 6},
	})
	if err != nil {
		t.Fatal(err)
	}
	moved := map[string]string{}
	for _, observation := range envelope.Observations {
		decoded, err := decoder.Decode(observation)
		if err != nil {
			t.Fatalf("decode %s: %v", observation.Signature, err)
		}
		for _, event := range decoded.Events {
			for _, effect := range event.Effects {
				moved[effect.ChainAssetID.String()+" "+effect.Address] = effect.RawAmount
			}
		}
	}
	for _, want := range []struct {
		asset           uuid.UUID
		address, amount string
	}{
		// Key 2 of a v0 transfer, loaded from a lookup table.
		{native, "7uTT8Xi5RWXzy7h9XL244GRgEycDYDhLjr3ZyNdXi8pZ", "1148000000"},
		// The owner of token account 9, loaded from a lookup table, and the owner of static account 2.
		{usdc, "EFFyyBKPnUoqNGYXxn4ynwXzRx3cLPPz6GuKgp7VzKbC", "-9997990"},
		{usdc, "58q7Tm8HXbFL9Jin1tDSyQK2ZBacZVgGd7TLVKS6iFkz", "9997990"},
	} {
		if got := moved[want.asset.String()+" "+want.address]; got != want.amount {
			t.Fatalf("%s moved %q, want %s as the node's balances say", want.address, got, want.amount)
		}
	}
}

// What the node answers when a block holds a transaction the source cannot read: index 1 of three.
func blockWith(t *testing.T, unreadable solanarpc.TransactionWithMeta) *solanarpc.GetBlockResult {
	t.Helper()
	readable := func(seed byte) solanarpc.TransactionWithMeta {
		return solanarpc.TransactionWithMeta{
			Transaction: renderedAccounts(t, solanago.Signature{seed}, solanago.PublicKey{seed}, solanago.SystemProgramID),
			Meta:        &solanarpc.TransactionMeta{Fee: 5000, PreBalances: []uint64{10_000, 1}, PostBalances: []uint64{5_000, 1}},
		}
	}
	block := testBlock(0x31, 0x30)
	block.Transactions = []solanarpc.TransactionWithMeta{readable(1), unreadable, readable(3)}
	return block
}

func strangerMeta() *solanarpc.TransactionMeta {
	return &solanarpc.TransactionMeta{Fee: 5000, PreBalances: []uint64{10_000, 1}, PostBalances: []uint64{5_000, 1}}
}

func TestATransactionTheSourceCannotReadIsNamedWithItsBlock(t *testing.T) {
	signature := solanago.Signature{2}
	payer := solanago.PublicKey{2}
	for _, test := range []struct {
		name      string
		rendering *solanarpc.DataBytesOrJSON
		named     string
		cause     string
	}{
		{"a wire encoding", solanarpc.DataBytesOrJSONFromBytes([]byte{1, 2, 3}), "(no readable signature)",
			"no transaction rendered as json accounts"},
		{"no body", nil, "(no readable signature)", "no transaction rendered as json accounts"},
		{"another shape", rawTransaction(t, map[string]any{"signatures": "one"}), "(no readable signature)",
			"not the node's json accounts rendering"},
		{"no signature", rawTransaction(t, map[string]any{"signatures": []string{},
			"accountKeys": []map[string]string{{"pubkey": payer.String()}}}), "(no readable signature)",
			"carries no signature"},
		{"a signature of 32 bytes", rawTransaction(t, map[string]any{"signatures": []string{payer.String()},
			"accountKeys": []map[string]string{{"pubkey": payer.String()}}}), "(no readable signature)",
			"first signature"},
		{"no account", rawTransaction(t, map[string]any{"signatures": []string{signature.String()},
			"accountKeys": []map[string]string{}}), signature.String(), "names no account"},
		{"an account of 64 bytes", rawTransaction(t, map[string]any{"signatures": []string{signature.String()},
			"accountKeys": []map[string]string{{"pubkey": payer.String()}, {"pubkey": signature.String()}}}),
			signature.String(), "account key 1"},
	} {
		t.Run(test.name, func(t *testing.T) {
			block := blockWith(t, solanarpc.TransactionWithMeta{Transaction: test.rendering, Meta: strangerMeta()})
			source := testSource(t, &fakeRPC{slot: 100, blocks: map[uint64]*solanarpc.GetBlockResult{100: block}})
			_, err := scantest.Collect(context.Background(), source, 100)
			var named *scan.ReadFailure
			want := fmt.Sprintf("Solana slot 100 block %s transaction 1 %s: ", block.Blockhash, test.named)
			if !errors.As(err, &named) || named.Reason != TransactionUnreadable ||
				!strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), test.cause) {
				t.Fatalf("error = %v, want %s naming %q and %q", err, TransactionUnreadable, want, test.cause)
			}
		})
	}
}

// The pass skips exactly the transaction it names, only in the block it names, and only while unreadable.
func TestAPassSkipsOnlyItsUnreadableTransactionInItsBlock(t *testing.T) {
	unreadable := solanarpc.TransactionWithMeta{
		Transaction: rawTransaction(t, map[string]any{"signatures": []string{solanago.Signature{2}.String()},
			"accountKeys": []map[string]string{{"pubkey": "not a key"}}}),
		Meta: strangerMeta(),
	}
	block := blockWith(t, unreadable)
	read := func(pass string) ([]string, error) {
		t.Helper()
		passed, err := ParsePassUnreadable(pass)
		if err != nil {
			t.Fatal(err)
		}
		source, err := NewRPCSource(&fakeRPC{slot: 100, blocks: map[uint64]*solanarpc.GetBlockResult{100: block}},
			RPCSourceConfig{PassUnreadable: passed})
		if err != nil {
			t.Fatal(err)
		}
		envelope, err := scantest.Collect(context.Background(), source, 100)
		var signatures []string
		for _, observation := range envelope.Observations {
			signatures = append(signatures, observation.Signature)
		}
		return signatures, err
	}

	hexHash := "0x" + hex.EncodeToString(block.Blockhash[:])
	for _, pass := range []string{
		solanago.Signature{2}.String() + "@" + block.Blockhash.String(),
		signatureHex(2) + "@" + hexHash,
	} {
		signatures, err := read(pass)
		if err != nil || len(signatures) != 2 || signatures[0] != (solanago.Signature{1}).String() ||
			signatures[1] != (solanago.Signature{3}).String() {
			t.Fatalf("pass %s: %v, %v; want the two readable transactions", pass, signatures, err)
		}
	}
	var named *scan.ReadFailure
	if _, err := read(solanago.Signature{2}.String() + "@" + solanago.Hash{0x44}.String()); !errors.As(err, &named) {
		t.Fatalf("a pass naming another block skipped the transaction: %v", err)
	}
	if _, err := read(solanago.Signature{9}.String() + "@" + block.Blockhash.String()); !errors.As(err, &named) {
		t.Fatalf("a pass naming another transaction skipped this one: %v", err)
	}
	// A readable transaction is read whatever a pass says.
	signatures, err := read(solanago.Signature{1}.String() + "@" + block.Blockhash.String() + "," +
		solanago.Signature{2}.String() + "@" + block.Blockhash.String())
	if err != nil || len(signatures) != 2 || signatures[0] != (solanago.Signature{1}).String() {
		t.Fatalf("a pass hid a readable transaction: %v, %v", signatures, err)
	}
}

func signatureHex(seed byte) string {
	signature := solanago.Signature{seed}
	return "0x" + hex.EncodeToString(signature[:])
}

func TestAPassEntryMustNameASignatureAndABlock(t *testing.T) {
	signature, hash := solanago.Signature{5}.String(), solanago.Hash{6}.String()
	passed, err := ParsePassUnreadable(" " + signature + "@" + hash + " ,, ")
	if err != nil || len(passed) != 1 || passed[signature] != hash {
		t.Fatalf("pass = %v, %v", passed, err)
	}
	for _, entry := range []string{
		signature, signature + "@", "@" + hash, hash + "@" + hash, signature + "@" + signature, "x@" + hash,
	} {
		if _, err := ParsePassUnreadable(entry); err == nil || !strings.Contains(err.Error(), "<signature>@<block hash>") {
			t.Fatalf("entry %q = %v, want it refused", entry, err)
		}
	}
}
