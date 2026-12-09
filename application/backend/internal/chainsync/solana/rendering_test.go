package solana

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan/scantest"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/solana/solanatest"
	solanaclient "github.com/devforth/fiatless/application/backend/pkg/blockchains/solana/client"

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
	envelope, err := scantest.Collect[Observation](context.Background(), source, sampleSlot)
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
			_, err := scantest.Collect[Observation](context.Background(), source, 100)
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
		envelope, err := scantest.Collect[Observation](context.Background(), source, 100)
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

// A node that serves a block in the encoding it is asked for.
type encodingNode struct {
	*fakeRPC
	wire map[uint64][][]byte
}

func (n *encodingNode) GetBlockWithOpts(
	ctx context.Context, slot uint64, opts *solanarpc.GetBlockOpts,
) (*solanarpc.GetBlockResult, error) {
	if opts == nil || opts.Encoding != solanago.EncodingBase64 {
		return n.fakeRPC.GetBlockWithOpts(ctx, slot, opts)
	}
	served := *n.fakeRPC.blocks[slot]
	served.Transactions = append([]solanarpc.TransactionWithMeta(nil), served.Transactions...)
	for index := range served.Transactions {
		served.Transactions[index].Transaction = solanarpc.DataBytesOrJSONFromBytes(n.wire[slot][index])
	}
	return &served, nil
}

func (n *encodingNode) RPCCallWithCallback(
	ctx context.Context, method string, params []any, callback func(*http.Request, *http.Response) error,
) error {
	return solanatest.Serve(ctx, method, params, callback, n.GetBlockWithOpts)
}

// Agave rejects unknown v1 config bits until a release promotes one; solana-go then refuses the wire form, as the test asserts.
func TestAConfigBitTheWireDecoderDoesNotKnowDoesNotStopTheChain(t *testing.T) {
	payer := solanago.MustPublicKeyFromBase58("9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM")
	recipient := solanago.MustPublicKeyFromBase58("BiSoNHVpsVZW2F7rx2eQ59yQwKxzU5NvBcmKshCSUypi")
	message := solanago.Message{
		AccountKeys: []solanago.PublicKey{payer, recipient, solanago.SystemProgramID},
		Header:      solanago.MessageHeader{NumRequiredSignatures: 1, NumReadonlyUnsignedAccounts: 1},
		Instructions: []solanago.CompiledInstruction{{
			ProgramIDIndex: 2, Accounts: []uint16{0, 1}, Data: []byte{2, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0},
		}},
	}
	if _, err := message.SetVersion(solanago.MessageVersionV1); err != nil {
		t.Fatal(err)
	}
	signature := solanago.Signature{7}
	wire, err := (&solanago.Transaction{Signatures: []solanago.Signature{signature}, Message: message}).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	// Mask bit 5 with its four value bytes, after the addresses: the shape a promoted bit takes.
	mask := 1 + 3
	binary.LittleEndian.PutUint32(wire[mask:], 1<<5)
	values := 1 + 3 + 4 + 32 + 2 + 3*32
	wire = append(wire[:values], append([]byte{0, 0, 0, 0}, wire[values:]...)...)
	if _, err := solanago.TransactionFromBytes(wire); err == nil {
		t.Fatal("solana-go read the promoted config bit; the test no longer pins a wire decoder that lags Agave")
	}

	block := testBlock(0x41, 0x40)
	block.Transactions = []solanarpc.TransactionWithMeta{{
		Transaction: renderedAccounts(t, signature, payer, recipient, solanago.SystemProgramID),
		Version:     1,
		Meta: &solanarpc.TransactionMeta{
			Fee: 5000, PreBalances: []uint64{1_000_000_000, 0, 1}, PostBalances: []uint64{999_994_999, 1, 1},
		},
	}}
	node := &encodingNode{
		fakeRPC: &fakeRPC{slot: 100, blocks: map[uint64]*solanarpc.GetBlockResult{100: block}},
		wire:    map[uint64][][]byte{100: {wire}},
	}
	envelope, err := scantest.Collect[Observation](context.Background(), testSource(t, node), 100)
	if err != nil {
		t.Fatalf("a transaction the cluster executed stopped the chain: %v", err)
	}
	if len(envelope.Observations) != 1 || envelope.Observations[0].AccountKeys[1] != recipient.String() {
		t.Fatalf("observations = %+v, want the transfer to %s", envelope.Observations, recipient)
	}
}

// A node over HTTP that renders getBlock as asked: full carries the inner instructions, accounts does not.
type renderingNode struct {
	full     func(encoding string) string
	accounts func() string
	served   atomic.Int64
}

func (n *renderingNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var request struct {
		ID     json.RawMessage   `json:"id"`
		Params []json.RawMessage `json:"params"`
	}
	var options struct {
		Encoding           string `json:"encoding"`
		TransactionDetails string `json:"transactionDetails"`
	}
	if json.Unmarshal(body, &request) != nil || len(request.Params) < 2 ||
		json.Unmarshal(request.Params[1], &options) != nil {
		http.Error(w, "not a getBlock call", http.StatusBadRequest)
		return
	}
	result := n.accounts()
	if options.TransactionDetails != string(solanarpc.TransactionDetailsAccounts) {
		result = n.full(options.Encoding)
	}
	answer := `{"jsonrpc":"2.0","id":` + string(request.ID) + `,"result":` + result + `}`
	n.served.Add(int64(len(answer)))
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, answer)
}

func blockJSON(transactions []string) string {
	return `{"blockHeight":10,"blockTime":1700000000,"parentSlot":99,"blockhash":"` + solanago.Hash{0x51}.String() +
		`","previousBlockhash":"` + solanago.Hash{0x50}.String() + `","transactions":[` +
		strings.Join(transactions, ",") + `]}`
}

func accountsJSON(signature solanago.Signature, keys []solanago.PublicKey, pre, post []string) string {
	rendered := make([]string, 0, len(keys))
	for _, key := range keys {
		rendered = append(rendered, `{"pubkey":"`+key.String()+`","signer":false,"source":"lookupTable","writable":false}`)
	}
	return `{"transaction":{"signatures":["` + signature.String() + `"],"accountKeys":[` + strings.Join(rendered, ",") +
		`]},"meta":{"err":null,"fee":5000,"preBalances":[` + strings.Join(pre, ",") + `],"postBalances":[` +
		strings.Join(post, ",") + `],"preTokenBalances":[],"postTokenBalances":[],"status":{"Ok":null}},"version":0}`
}

func readOverHTTP(t *testing.T, node *renderingNode) (scan.BlockEnvelope[Observation], time.Duration) {
	t.Helper()
	server := httptest.NewServer(node)
	defer server.Close()
	source := testSource(t, solanaclient.NewRPC(server.URL, 0))
	start := time.Now()
	envelope, err := scantest.Collect[Observation](context.Background(), source, 100)
	if err != nil {
		t.Fatalf("read the block: %v", err)
	}
	return envelope, time.Since(start)
}

// 63 inner instructions of 10 KiB each, the most a transaction may: full renders them, quadratic to decode.
func TestInnerInstructionDataIsNeitherDownloadedNorDecoded(t *testing.T) {
	const transactions = 5
	payers := make([]solanago.PublicKey, transactions)
	for index := range payers {
		payers[index] = solanago.PublicKey{0x60, byte(index)}
	}
	payee := solanago.PublicKey{0x70}
	node := &renderingNode{
		accounts: func() string {
			rendered := make([]string, 0, transactions)
			for index, payer := range payers {
				rendered = append(rendered, accountsJSON(solanago.Signature{0x60, byte(index)},
					[]solanago.PublicKey{payer, payee, solanago.SystemProgramID},
					[]string{"10000000", "0", "1"}, []string{"9995000", "0", "1"}))
			}
			return blockJSON(rendered)
		},
		full: func(encoding string) string {
			data := `{"programIdIndex":2,"accounts":[0,1],"data":"` + strings.Repeat("z", 13_990) + `","stackHeight":2}`
			inner := strings.TrimSuffix(strings.Repeat(data+",", 63), ",")
			rendered := make([]string, 0, transactions)
			for index, payer := range payers {
				transaction, err := solanago.NewTransaction([]solanago.Instruction{
					solanago.NewInstruction(solanago.SystemProgramID, solanago.AccountMetaSlice{
						solanago.Meta(payer).WRITE().SIGNER(), solanago.Meta(payee).WRITE()}, []byte{2, 0, 0, 0}),
				}, solanago.Hash{1}, solanago.TransactionPayer(payer))
				if err != nil {
					t.Fatal(err)
				}
				transaction.Signatures = []solanago.Signature{{0x60, byte(index)}}
				body := ""
				if encoding == string(solanago.EncodingJSON) {
					encoded, _ := json.Marshal(transaction)
					body = string(encoded)
				} else {
					body = `["` + transaction.MustToBase64() + `","base64"]`
				}
				rendered = append(rendered, `{"transaction":`+body+`,"meta":{"err":null,"fee":5000,`+
					`"preBalances":[10000000,0,1],"postBalances":[9995000,0,1],"innerInstructions":[{"index":0,`+
					`"instructions":[`+inner+`]}],"logMessages":[],"preTokenBalances":[],"postTokenBalances":[],`+
					`"rewards":[],"loadedAddresses":{"writable":[],"readonly":[]},"status":{"Ok":null}},"version":"legacy"}`)
			}
			return blockJSON(rendered)
		},
	}
	envelope, elapsed := readOverHTTP(t, node)
	if len(envelope.Observations) != transactions || envelope.Observations[0].AccountKeys[1] != payee.String() {
		t.Fatalf("observations = %+v, want the %d transfers", envelope.Observations, transactions)
	}
	if served := node.served.Load(); served > 64<<10 || elapsed > 5*time.Second {
		t.Fatalf("the block took %v and %d bytes to read: the inner instructions were downloaded", elapsed, served)
	}
}

// Set by race_detector_test.go.
var raceDetector bool

// The heaviest block json accounts can render under the client's response cap, read and decoded in time.
func TestABlockAtTheResponseCapIsReadInsideTheRun(t *testing.T) {
	if raceDetector {
		t.Skip("the race detector's slowdown says nothing about the run's budget")
	}
	const transactions, keysEach = 400, 256
	balances := strings.Split(strings.TrimSuffix(strings.Repeat("1000000,", keysEach), ","), ",")
	body := ""
	node := &renderingNode{
		accounts: func() string {
			if body != "" {
				return body
			}
			rendered := make([]string, 0, transactions)
			for index := 0; index < transactions; index++ {
				keys := make([]solanago.PublicKey, keysEach)
				for key := range keys {
					keys[key] = solanago.PublicKey{0x80, byte(index), byte(index >> 8), byte(key)}
				}
				rendered = append(rendered, accountsJSON(solanago.Signature{0x80, byte(index), byte(index >> 8)},
					keys, balances, balances))
			}
			body = blockJSON(rendered)
			return body
		},
		full: func(string) string { return `null` },
	}
	node.accounts()
	envelope, elapsed := readOverHTTP(t, node)
	decoder, err := NewDecoder(Asset{ChainAssetID: uuid.New(), Decimals: 9}, nil)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	for _, observation := range envelope.Observations {
		if _, err := decoder.Decode(observation); err != nil {
			t.Fatal(err)
		}
	}
	elapsed += time.Since(start)
	if len(envelope.Observations) != transactions {
		t.Fatalf("observations = %d, want %d", len(envelope.Observations), transactions)
	}
	// Linear in the body, so the cap scales it; two thirds of the live drain's 45 s run (runtime.go).
	atCap := time.Duration(float64(elapsed) * float64(solanaclient.MaximumResponseBytes) / float64(len(body)))
	if atCap > 30*time.Second {
		t.Fatalf("%d bytes read and decoded in %v, %v at the %d-byte cap: past the run", len(body), elapsed, atCap,
			solanaclient.MaximumResponseBytes)
	}
	t.Logf("%d transactions of %d keys, %s bytes: %v, %v at the cap", transactions, keysEach,
		strconv.Itoa(len(body)), elapsed, atCap)
}
