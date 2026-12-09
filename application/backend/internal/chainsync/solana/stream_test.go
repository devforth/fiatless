package solana

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/solana/solanatest"
	"github.com/devforth/fiatless/application/backend/pkg/httpclient"

	solanago "github.com/gagliardetto/solana-go"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
)

// A node whose getBlock answer is body, and whose block store holds only the block after slot 100.
type answeringNode struct {
	*fakeRPC
	body func() io.Reader
}

func (n *answeringNode) RPCCallWithCallback(
	ctx context.Context, _ string, _ []any, callback func(*http.Request, *http.Response) error,
) error {
	return solanatest.Answer(ctx, n.body(), callback)
}

func answering(body func() io.Reader) *answeringNode {
	return &answeringNode{fakeRPC: &fakeRPC{slot: 102,
		blocks:     map[uint64]*solanarpc.GetBlockResult{102: testBlock(0x66, 0x64)},
		parentSlot: map[uint64]uint64{102: 99}}, body: body}
}

const (
	streamedBlockhash = "79paNCbA3zdviuzs6fC8MRFva8qUcGuhipRYMazEAUEf"
	streamedParent    = "9pnBWpN2LCtUBuB8yZsZtN9aCke1LeQPXafM938xATqD"
)

func streamedTransaction(signature solanago.Signature, meta string) string {
	return `{"transaction":{"signatures":["` + signature.String() + `"],"accountKeys":[{"pubkey":"` +
		solanago.PublicKey{9}.String() + `","signer":true,"writable":true}]},"meta":` + meta + `,"version":0}`
}

const plainMeta = `{"err":null,"fee":5000,"preBalances":[10000],"postBalances":[5000],"preTokenBalances":[],` +
	`"postTokenBalances":[]}`

// head + count transactions + tail, generated as they are read.
func streamedBlock(head string, count int, transaction func(int) string, tail string) func() io.Reader {
	return func() io.Reader {
		readers := []io.Reader{strings.NewReader(`{"jsonrpc":"2.0","result":{` + head + `"transactions":[`)}
		readers = append(readers, &generatedTransactions{count: count, transaction: transaction})
		readers = append(readers, strings.NewReader(`]`+tail+`},"id":1}`))
		return io.MultiReader(readers...)
	}
}

type generatedTransactions struct {
	count, next int
	transaction func(int) string
	pending     string
}

func (g *generatedTransactions) Read(p []byte) (int, error) {
	for g.pending == "" {
		if g.next == g.count {
			return 0, io.EOF
		}
		g.pending = g.transaction(g.next)
		if g.next > 0 {
			g.pending = "," + g.pending
		}
		g.next++
	}
	read := copy(p, g.pending)
	g.pending = g.pending[read:]
	return read, nil
}

func readStreamed(t *testing.T, node RPC) ([]Observation, error) {
	t.Helper()
	var observations []Observation
	_, err := testSource(t, node).Block(context.Background(), 100, func(observation Observation) error {
		observations = append(observations, observation)
		return nil
	})
	return observations, err
}

// No block holds 200,000 transactions: past that the answer is a broken node's, named and no longer read.
func TestAnAnswerListingMoreTransactionsThanABlockHoldsIsRefusedByName(t *testing.T) {
	head := `"blockhash":"` + streamedBlockhash + `","previousBlockhash":"` + streamedParent + `",`
	tiny := streamedTransaction(solanago.Signature{1}, plainMeta)
	read := 0
	_, err := testSource(t, answering(streamedBlock(head, maxBlockTransactions+1, func(int) string { return tiny },
		`,"blockTime":1700000000`))).Block(context.Background(), 100, func(Observation) error {
		read++
		return nil
	})
	var named *scan.ReadFailure
	if !errors.As(err, &named) || named.Reason != NodeResponseTooLarge ||
		!strings.Contains(err.Error(), fmt.Sprintf("more than %d transactions", maxBlockTransactions)) ||
		read != maxBlockTransactions {
		t.Fatalf("an answer of %d transactions = %v after %d, want the named refusal at %d", maxBlockTransactions+1,
			err, read, maxBlockTransactions)
	}
}

// A transaction of 96 accounts renders in about 70 KB; one past 1 MiB is no transaction and is never held.
func TestATransactionLargerThanAnyValidOneIsRefusedByName(t *testing.T) {
	head := `"blockhash":"` + streamedBlockhash + `","previousBlockhash":"` + streamedParent + `",`
	balances := strings.TrimSuffix(strings.Repeat("1,", maxTransactionBytes/2), ",")
	huge := streamedTransaction(solanago.Signature{1}, `{"err":null,"fee":5000,"preBalances":[`+balances+
		`],"postBalances":[1],"preTokenBalances":[],"postTokenBalances":[]}`)
	_, err := readStreamed(t, answering(streamedBlock(head, 1, func(int) string { return huge }, `,"blockTime":1`)))
	var named *scan.ReadFailure
	if !errors.As(err, &named) || named.Reason != NodeResponseTooLarge || !errors.Is(err, httpclient.ErrResponseTooLarge) ||
		!strings.Contains(err.Error(), "SOLANA_NODE_URL") {
		t.Fatalf("a transaction past 1 MiB = %v, want the named refusal", err)
	}
}

// Observations carry the block hash, so it must come first, as Agave writes it.
func TestTransactionsBeforeTheBlockHashAreRefused(t *testing.T) {
	tiny := streamedTransaction(solanago.Signature{1}, plainMeta)
	observations, err := readStreamed(t, answering(streamedBlock(``, 1, func(int) string { return tiny },
		`,"blockhash":"`+streamedBlockhash+`","previousBlockhash":"`+streamedParent+`","blockTime":1`)))
	if err == nil || !strings.Contains(err.Error(), "listed the transactions before the block hash") ||
		len(observations) != 0 {
		t.Fatalf("transactions before the block hash = %d observations, %v; want them refused", len(observations), err)
	}
}

// A mint or owner that is no key, or a mistyped metadata field, is a transaction this release cannot read:
// named, with its signature, so an operator's pass can clear it; never a decode failure with no door.
func TestUnreadableMetadataIsNamedWithItsSignature(t *testing.T) {
	head := `"blockhash":"` + streamedBlockhash + `","previousBlockhash":"` + streamedParent + `",`
	signature := solanago.Signature{4}
	for name, meta := range map[string]string{
		"a mint that is no key": `{"err":null,"fee":5000,"preBalances":[10000],"postBalances":[5000],` +
			`"preTokenBalances":[{"accountIndex":0,"mint":"not-a-key","uiTokenAmount":{"amount":"1","decimals":6}}],` +
			`"postTokenBalances":[]}`,
		"an owner that is no key": `{"err":null,"fee":5000,"preBalances":[10000],"postBalances":[5000],` +
			`"preTokenBalances":[],"postTokenBalances":[{"accountIndex":0,"mint":"` + solanago.PublicKey{7}.String() +
			`","owner":"0x00","uiTokenAmount":{"amount":"1","decimals":6}}]}`,
		"a fee that is no number": `{"err":null,"fee":"5000","preBalances":[10000],"postBalances":[5000]}`,
	} {
		t.Run(name, func(t *testing.T) {
			body := streamedBlock(head, 1, func(int) string { return streamedTransaction(signature, meta) },
				`,"blockTime":1`)
			_, err := readStreamed(t, answering(body))
			var named *scan.ReadFailure
			if !errors.As(err, &named) || named.Reason != TransactionUnreadable ||
				!strings.Contains(err.Error(), signature.String()) {
				t.Fatalf("%s = %v, want %s naming %s", name, err, TransactionUnreadable, signature)
			}
			passed, err := ParsePassUnreadable(signature.String() + "@" + streamedBlockhash)
			if err != nil {
				t.Fatal(err)
			}
			source, err := NewRPCSource(answering(body), RPCSourceConfig{PassUnreadable: passed})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := source.Block(context.Background(), 100, func(Observation) error { return nil }); err != nil {
				t.Fatalf("%s with the operator's pass = %v, want the transaction skipped", name, err)
			}
		})
	}
}

// A node that began serving a block holds one there: an answer cut mid-way is a failed read, never proof that
// the slot is empty, whatever the block store lists next.
func TestABlockCutMidwayIsNeverProvenEmpty(t *testing.T) {
	head := `"blockhash":"` + streamedBlockhash + `","previousBlockhash":"` + streamedParent + `",`
	tiny := streamedTransaction(solanago.Signature{1}, plainMeta)
	cut := func() io.Reader {
		whole, _ := io.ReadAll(streamedBlock(head, 3, func(int) string { return tiny }, `,"blockTime":1`)())
		return strings.NewReader(string(whole[:len(whole)/2]))
	}
	node := answering(cut)
	if _, err := testSource(t, node).Header(context.Background(), 100); !errors.Is(err, scan.ErrNoBlockAtPosition) {
		t.Fatalf("premise: the node's block store proves slot 100 empty, got %v", err)
	}
	if _, err := readStreamed(t, node); err == nil || errors.Is(err, scan.ErrNoBlockAtPosition) {
		t.Fatalf("a block cut midway = %v, want a failed read, never a skipped slot", err)
	}
}

// SOL-MAX: transactions are decoded across cores, and still handed over in block order.
func TestTransactionsDecodedAcrossCoresAreVisitedInBlockOrder(t *testing.T) {
	head := `"blockhash":"` + streamedBlockhash + `","previousBlockhash":"` + streamedParent + `",`
	const count = 500
	observations, err := readStreamed(t, answering(streamedBlock(head, count, func(index int) string {
		// Some take longer to decode than others, so a pool that handed results over as they finish would reorder.
		balances := strings.TrimSuffix(strings.Repeat("10000,", 1+index%7*300), ",")
		return streamedTransaction(solanago.Signature{byte(index), byte(index >> 8), 1}, `{"err":null,"fee":5000,`+
			`"preBalances":[`+balances+`],"postBalances":[`+balances+`],"preTokenBalances":[],"postTokenBalances":[]}`)
	}, `,"blockTime":1`)))
	if err != nil || len(observations) != count {
		t.Fatalf("read %d of %d transactions: %v", len(observations), count, err)
	}
	for index, observation := range observations {
		if want := (solanago.Signature{byte(index), byte(index >> 8), 1}).String(); observation.Signature != want ||
			observation.TransactionIndex != uint64(index) {
			t.Fatalf("visit %d got transaction %d (%s), want %s: the block's order", index,
				observation.TransactionIndex, observation.Signature, want)
		}
	}
}

// The first refusal in block order is the read's outcome, as a sequential read would end there, and nothing after it
// is handed over.
func TestTheFirstRefusalInBlockOrderEndsTheRead(t *testing.T) {
	head := `"blockhash":"` + streamedBlockhash + `","previousBlockhash":"` + streamedParent + `",`
	unreadable := solanago.Signature{4}
	balances := strings.TrimSuffix(strings.Repeat("1,", maxTransactionBytes/2), ",")
	observations, err := readStreamed(t, answering(streamedBlock(head, 60, func(index int) string {
		switch index {
		case 5:
			return streamedTransaction(unreadable, `{"err":null,"fee":"5000","preBalances":[1],"postBalances":[1]}`)
		case 50:
			return streamedTransaction(solanago.Signature{50}, `{"err":null,"fee":5000,"preBalances":[`+balances+
				`],"postBalances":[1],"preTokenBalances":[],"postTokenBalances":[]}`)
		}
		return streamedTransaction(solanago.Signature{byte(index), 1}, plainMeta)
	}, `,"blockTime":1`)))
	var named *scan.ReadFailure
	if !errors.As(err, &named) || named.Reason != TransactionUnreadable || !strings.Contains(err.Error(),
		unreadable.String()) || len(observations) != 5 {
		t.Fatalf("a block refused at transaction 5 and too large at 50 = %v after %d visits, want transaction 5's "+
			"refusal after 5", err, len(observations))
	}
}

// CC-50: a panic in the read's own goroutines would end the process; it is the transaction's named refusal instead.
func TestAPanicInTheReadIsTheTransactionsRefusal(t *testing.T) {
	head := `"blockhash":"` + streamedBlockhash + `","previousBlockhash":"` + streamedParent + `",`
	visits := 0
	_, err := testSource(t, answering(streamedBlock(head, 20, func(index int) string {
		return streamedTransaction(solanago.Signature{byte(index), 1}, plainMeta)
	}, `,"blockTime":1`))).Block(context.Background(), 100, func(Observation) error {
		if visits == 2 {
			panic("a decoder bug")
		}
		visits++
		return nil
	})
	var named *scan.ReadFailure
	if !errors.As(err, &named) || named.Reason != TransactionUnreadable ||
		!strings.Contains(err.Error(), "transaction 2: reading it panicked: a decoder bug") || visits != 2 {
		t.Fatalf("a visit that panics at transaction 2 = %v after %d visits, want %s naming it", err, visits,
			TransactionUnreadable)
	}
}

// Codex R12: a read that panics on a transaction every time is named solana_transaction_unreadable, and the operator's
// SOLANA_CANONICAL_PASS_UNREADABLE entry for its signature in that block now clears it, in the decode as in the visit;
// another block's entry, or none, still holds the read.
func TestAPanickingTransactionIsPassedOnlyByItsEntryForThatBlock(t *testing.T) {
	head := `"blockhash":"` + streamedBlockhash + `","previousBlockhash":"` + streamedParent + `",`
	panicking := solanago.Signature{2, 1}
	at := blockRef{position: 100, blockhash: solanago.MustHashFromBase58(streamedBlockhash)}
	at.hash = at.blockhash.String()
	for _, test := range []struct {
		name, pass string
		passed     bool
	}{
		{"no entry", "", false},
		{"its entry", panicking.String() + "@" + streamedBlockhash, true},
		{"another block's entry", panicking.String() + "@" + streamedParent, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			pass, err := ParsePassUnreadable(test.pass)
			if err != nil {
				t.Fatal(err)
			}
			source, err := NewRPCSource(answering(streamedBlock(head, 20, func(index int) string {
				return streamedTransaction(solanago.Signature{byte(index), 1}, plainMeta)
			}, `,"blockTime":1`)), RPCSourceConfig{PassUnreadable: pass})
			if err != nil {
				t.Fatal(err)
			}
			visited := 0
			_, err = source.Block(context.Background(), 100, func(observation Observation) error {
				if observation.Signature == panicking.String() {
					panic("a decoder bug")
				}
				visited++
				return nil
			})
			var named *scan.ReadFailure
			refused := errors.As(err, &named) && named.Reason == TransactionUnreadable
			if refused == test.passed || test.passed && (err != nil || visited != 19) {
				t.Fatalf("a visit panicking on transaction 2 = %v after %d visits, want passed %t", err, visited,
					test.passed)
			}

			raw := json.RawMessage(streamedTransaction(panicking, plainMeta))
			passed, err := source.recoverRead(at, 2, func() string { return firstSignature(raw) }, func() (bool, error) {
				panic("a decoder bug")
			})
			var read settled
			refused = errors.As(err, &read) && errors.As(read.err, &named) && named.Reason == TransactionUnreadable
			if passed != test.passed || refused == test.passed {
				t.Fatalf("a decode panicking on transaction 2 = passed %t, %v; want passed %t", passed, err,
					test.passed)
			}
		})
	}
}

// A run of whitespace before a transaction is held to the limit on its own, as encoding/json's reader held it: under
// 1 MiB of it the transaction reads, past 1 MiB the answer is refused by name.
func TestWhitespaceBeforeATransactionIsHeldToTheLimitOnItsOwn(t *testing.T) {
	head := `"blockhash":"` + streamedBlockhash + `","previousBlockhash":"` + streamedParent + `",`
	tiny := streamedTransaction(solanago.Signature{1}, plainMeta)
	for run, refused := range map[int]bool{maxTransactionBytes - 64: false, maxTransactionBytes + 1: true} {
		observations, err := readStreamed(t, answering(func() io.Reader {
			return strings.NewReader(`{"jsonrpc":"2.0","result":{` + head + `"transactions":[` +
				strings.Repeat(" ", run) + tiny + `],"blockTime":1},"id":1}`)
		}))
		var named *scan.ReadFailure
		tooLarge := errors.As(err, &named) && named.Reason == NodeResponseTooLarge
		if tooLarge != refused || !refused && len(observations) != 1 {
			t.Fatalf("a transaction after %d bytes of whitespace = %d transactions, %v; want refused %t", run,
				len(observations), err, refused)
		}
	}
}

// The jsontext reader takes what encoding/json took: a name given twice and a string that is not UTF-8.
func TestTheReaderTakesWhatEncodingJSONTook(t *testing.T) {
	head := `"blockhash":"` + streamedBlockhash + `","previousBlockhash":"` + streamedParent + `",`
	tiny := streamedTransaction(solanago.Signature{1}, plainMeta)
	for name, envelope := range map[string]string{
		"a name given twice": `{"jsonrpc":"2.0","jsonrpc":"2.0","result":{`,
		"invalid UTF-8":      "{\"jsonrpc\":\"2.\xff0\",\"result\":{",
	} {
		observations, err := readStreamed(t, answering(func() io.Reader {
			return strings.NewReader(envelope + head + `"transactions":[` + tiny + `],"blockTime":1},"id":1}`)
		}))
		if err != nil || len(observations) != 1 {
			t.Fatalf("an answer with %s = %d transactions, %v; want it read as encoding/json read it", name,
				len(observations), err)
		}
	}
}
