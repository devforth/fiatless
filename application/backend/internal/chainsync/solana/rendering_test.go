package solana

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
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

// In a recorded block every signature is one account's the rendering marks as a signer, the fee payer first.
func TestARecordedRenderingNamesEverySigner(t *testing.T) {
	raw, err := os.ReadFile("testdata/mainnet-467234496-accounts.json")
	if err != nil {
		t.Fatal(err)
	}
	var block struct {
		Transactions []json.RawMessage `json:"transactions"`
	}
	if err := json.Unmarshal(raw, &block); err != nil || len(block.Transactions) != 7 {
		t.Fatalf("%d transactions, %v", len(block.Transactions), err)
	}
	for index, raw := range block.Transactions {
		var entry renderedEntry
		if err := json.Unmarshal(raw, &entry); err != nil {
			t.Fatal(err)
		}
		id, keys, err := renderedTransaction(entry.Transaction)
		if err != nil {
			t.Fatal(err)
		}
		var signatures struct{ Signatures []string }
		if err := json.Unmarshal(entry.Transaction, &signatures); err != nil {
			t.Fatal(err)
		}
		signature, signers, sender := signedBy(raw)
		if signature != id || sender != keys[0] || !slices.Equal(signers, keys[:len(signatures.Signatures)]) {
			t.Errorf("transaction %d: %s signed by %v, sent by %q, want %s and %v", index, signature, signers, sender,
				id, keys[:len(signatures.Signatures)])
		}
	}
}

// Every account marked as a signer is one; the first is the sender only when they are the message's first ones, one a
// signature.
func TestARenderingNamesItsSenderOnlyWhenItShowsEverySigner(t *testing.T) {
	one, two := solanago.PublicKey{1}.String(), solanago.PublicKey{2}.String()
	key := func(pubkey any, signer any) map[string]any { return map[string]any{"pubkey": pubkey, "signer": signer} }
	for name, test := range map[string]struct {
		signatures int
		keys       []any
		signers    []string
		sender     string
	}{
		"every one":                 {2, []any{key(one, true), key(two, true), key("not-a-key", false)}, []string{one, two}, one},
		"a mark fewer":              {2, []any{key(one, true), key(two, false)}, []string{one}, ""},
		"a mark more":               {1, []any{key(one, true), key(two, true)}, []string{one, two}, ""},
		"a mark more, no key":       {1, []any{key(one, true), key("not-a-key", true)}, []string{one}, ""},
		"no account":                {1, nil, nil, ""},
		"a mark on another account": {1, []any{key(one, false), key(two, true)}, []string{two}, ""},
		"a signer's key garbled":    {2, []any{key("not-a-key", true), key(two, true)}, []string{two}, ""},
		"a signer's key mistyped":   {1, []any{key(1, true), key(two, false)}, nil, ""},
		"marks as text":             {1, []any{key(one, "true"), key(two, "false")}, nil, ""},
		"accounts as text":          {1, []any{one, two}, nil, ""},
	} {
		signatures := []string{}
		for seed := range test.signatures {
			signatures = append(signatures, solanago.Signature{byte(seed + 1)}.String())
		}
		raw, err := json.Marshal(map[string]any{"transaction": map[string]any{"signatures": signatures,
			"accountKeys": test.keys}})
		if err != nil {
			t.Fatal(err)
		}
		if signature, signers, sender := signedBy(raw); signature != signatures[0] || sender != test.sender ||
			!slices.Equal(signers, test.signers) {
			t.Errorf("%s: %s signed by %v, sent by %q, want %v and %q", name, signature, signers, sender, test.signers,
				test.sender)
		}
	}
}

// A person's skips, by transaction and block, and everything a read asked about.
type skipped struct {
	transaction, block string
	asked              []scan.Unreadable
}

func (s *skipped) by(_ context.Context, unread scan.Unreadable) (bool, error) {
	s.asked = append(s.asked, unread)
	return unread.TxHash == s.transaction && unread.BlockHash == s.block, nil
}

// A skip leaves out exactly the transaction it names, only in the block it names, and is asked once, only of the first
// transaction that stops the block.
func TestASkipLeavesOutOnlyItsUnreadableTransactionInItsBlock(t *testing.T) {
	payer := solanago.PublicKey{7}.String()
	unreadable := solanarpc.TransactionWithMeta{
		Transaction: rawTransaction(t, map[string]any{"signatures": []string{solanago.Signature{2}.String()},
			"accountKeys": []map[string]any{{"pubkey": payer, "signer": true}, {"pubkey": "not a key", "signer": false},
				{"pubkey": solanago.PublicKey{8}.String()}, {"pubkey": 9, "signer": false}}}),
		Meta: strangerMeta(),
	}
	block := blockWith(t, unreadable)
	read := func(skips *skipped) ([]string, error) {
		t.Helper()
		config := RPCSourceConfig{}
		if skips != nil {
			config.Skipped = skips.by
		}
		source, err := NewRPCSource(&fakeRPC{slot: 100, blocks: map[uint64]*solanarpc.GetBlockResult{100: block}}, config)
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

	skips := &skipped{transaction: solanago.Signature{2}.String(), block: block.Blockhash.String()}
	signatures, err := read(skips)
	if err != nil || len(signatures) != 2 || signatures[0] != (solanago.Signature{1}).String() ||
		signatures[1] != (solanago.Signature{3}).String() {
		t.Fatalf("skipped: %v, %v; want the two readable transactions", signatures, err)
	}
	// What it cannot read hides nobody who signed it.
	if len(skips.asked) != 1 || skips.asked[0].Position != 100 || skips.asked[0].Sender != payer ||
		!slices.Equal(skips.asked[0].Signers, []string{payer}) {
		t.Fatalf("asked %+v, want the one transaction with its slot and who signed it", skips.asked)
	}
	for name, skips := range map[string]*skipped{
		"nobody is asked":          nil,
		"no one skipped it":        {},
		"skipped in another block": {transaction: solanago.Signature{2}.String(), block: solanago.Hash{0x44}.String()},
		"another one is skipped":   {transaction: solanago.Signature{1}.String(), block: block.Blockhash.String()},
	} {
		var named *scan.ReadFailure
		if _, err := read(skips); !errors.As(err, &named) || named.Reason != TransactionUnreadable {
			t.Fatalf("%s: %v, want %s", name, err, TransactionUnreadable)
		}
	}
	// A readable transaction is read whatever a person skipped.
	block.Transactions[1] = block.Transactions[2]
	skips = &skipped{transaction: solanago.Signature{1}.String(), block: block.Blockhash.String()}
	if signatures, err := read(skips); err != nil || len(signatures) != 3 || skips.asked != nil {
		t.Fatalf("a skip hid a readable transaction: %v, %v, asked %+v", signatures, err, skips.asked)
	}
	// With no readable first signature nothing names it for a person: the read stops and nobody is asked.
	block.Transactions[1].Transaction = rawTransaction(t, map[string]any{"signatures": []string{"none"}})
	if _, err := read(skips); err == nil || !strings.Contains(err.Error(), "no readable signature") || skips.asked != nil {
		t.Fatalf("a transaction with no id: %v, asked %+v; want the block unread and nobody asked", err, skips.asked)
	}
}

// The question failed, so nobody skipped it, and the node did serve the block: nothing asks whether the slot is empty.
func TestAFailedQuestionIsNeverASkip(t *testing.T) {
	block := blockWith(t, solanarpc.TransactionWithMeta{
		Transaction: rawTransaction(t, map[string]any{"signatures": []string{solanago.Signature{2}.String()}}),
		Meta:        strangerMeta(),
	})
	lost := errors.New("the database went away")
	node := &fakeRPC{slot: 100, blocks: map[uint64]*solanarpc.GetBlockResult{100: block}}
	source, err := NewRPCSource(node, RPCSourceConfig{Skipped: func(context.Context, scan.Unreadable) (bool, error) {
		return true, lost
	}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = scantest.Collect(context.Background(), source, 100)
	var named *scan.ReadFailure
	if !errors.As(err, &named) || named.Reason != TransactionUnreadable || !errors.Is(err, lost) {
		t.Fatalf("error = %v, want the %s failure with the database's", err, TransactionUnreadable)
	}
}
