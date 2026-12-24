package solana

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"runtime/metrics"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	solanaclient "github.com/devforth/fiatless/application/backend/internal/blockchains/solana/client"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
)

const (
	// Agave's MAX_BLOCK_UNITS (100M since SIMD-0286) over the cheapest transaction that loads 96 accounts: one
	// signature (720), the fee payer's write lock (300), two compute-budget instructions (300) and one loaded page (8).
	protocolMaxTransactions = 100_000_000 / 1_340
	// v1's account lock limit: every account but the payer and the compute-budget program a USDC token account.
	maxAccounts = 96
	// The live Solana run, and the most of its 90 s lease a block's read may take (scan.Config.ReadWithinLease).
	solanaRun       = 45 * time.Second
	solanaReadBound = 90*time.Second - 5*time.Second
)

func testKey(seed string, index int) solanago.PublicKey {
	sum := sha256.Sum256(fmt.Appendf(nil, "%s-%d", seed, index))
	return solanago.PublicKeyFromBytes(sum[:])
}

// One transaction as Agave renders it in accounts: every token account's balance, before and after, unchanged.
func amplifiedTransaction() string {
	var b strings.Builder
	balances := strings.TrimSuffix(strings.Repeat("2039280,", maxAccounts), ",")
	b.WriteString(`{"meta":{"err":null,"fee":5000,"postBalances":[`)
	b.WriteString(balances)
	b.WriteString(`],"postTokenBalances":[`)
	tokenBalances := func() {
		for index := 2; index < maxAccounts; index++ {
			if index > 2 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, `{"accountIndex":%d,"mint":%q,"owner":%q,"programId":%q,"uiTokenAmount":`+
				`{"amount":"36699995","decimals":6,"uiAmount":36.699995,"uiAmountString":"36.699995"}}`,
				index, usdcMint, testKey("owner", index), solanago.TokenProgramID)
		}
	}
	tokenBalances()
	// The payer's balance falls by the fee alone, so the fee is all the decoder emits.
	b.WriteString(`],"preBalances":[2044280,`)
	b.WriteString(strings.TrimSuffix(strings.Repeat("2039280,", maxAccounts-1), ","))
	b.WriteString(`],"preTokenBalances":[`)
	tokenBalances()
	b.WriteString(`],"status":{"Ok":null},"computeUnitsConsumed":300},"transaction":{"accountKeys":[`)
	for index := range maxAccounts {
		if index > 0 {
			b.WriteByte(',')
		}
		source := "lookupTable"
		if index < 2 {
			source = "transaction"
		}
		fmt.Fprintf(&b, `{"pubkey":%q,"signer":%t,"source":%q,"writable":%t}`,
			testKey("account", index), index == 0, source, index == 0)
	}
	signature := solanago.SignatureFromBytes(append(testKey("signature", 0).Bytes(), testKey("signature", 1).Bytes()...))
	b.WriteString(`],"signatures":["`)
	b.WriteString(signature.String())
	b.WriteString(`"]},"version":1}`)
	return b.String()
}

// A node that renders a block of count amplified transactions without holding it.
func amplifiedNode(t *testing.T, count int) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	transaction := []byte(amplifiedTransaction())
	served := new(atomic.Int64)
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		write := func(part []byte) {
			written, _ := w.Write(part)
			served.Add(int64(written))
		}
		write([]byte(`{"jsonrpc":"2.0","result":{"previousBlockhash":"` + solanago.Hash(testKey("parent", 0)).String() +
			`","blockhash":"` + solanago.Hash(testKey("block", 0)).String() + `","parentSlot":99,"transactions":[`))
		for index := range count {
			if index > 0 {
				write([]byte{','})
			}
			write(transaction)
		}
		write([]byte(`],"blockTime":1700000000,"blockHeight":90},"id":1}`))
	}))
	t.Cleanup(node.Close)
	return node, served
}

// What the scanner keeps of a block: decoded transactions that carry events.
func readAsTheScannerDoes(t *testing.T, source *RPCSource, slot uint64) ([]scan.DecodedTransaction, uint64, error) {
	t.Helper()
	decoder, err := NewDecoder(Asset{ChainAssetID: uuid.New(), Decimals: 9},
		map[string]Asset{usdcMint: {ChainAssetID: uuid.New(), Decimals: 6}})
	if err != nil {
		t.Fatal(err)
	}
	// solana-go's JSON library builds its tables on first use, once per process: not the block's.
	var warm solanago.Hash
	if err := json.Unmarshal([]byte(`"`+warm.String()+`"`), &warm); err != nil {
		t.Fatal(err)
	}
	// The live heap at each collection: what is held, not garbage awaiting the next.
	live := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
	runtime.GC()
	metrics.Read(live)
	base, peak := live[0].Value.Uint64(), live[0].Value.Uint64()
	var kept []scan.DecodedTransaction
	_, err = source.Block(context.Background(), slot, func(observation Observation) error {
		decoded, err := decoder.Decode(observation)
		if err != nil {
			return err
		}
		if len(decoded.Events) > 0 {
			kept = append(kept, decoded)
		}
		if len(kept)%500 == 0 {
			metrics.Read(live)
			peak = max(peak, live[0].Value.Uint64())
		}
		return nil
	})
	return kept, peak - min(peak, base), err
}

// Set by race_detector_test.go.
var raceDetector bool

// Agave renders every token account a transaction names, so a block of the cheapest
// transactions loading 96 accounts each runs to gigabytes; read a transaction at a time it is read whole, in
// memory that grows with what the scanner keeps, never with the answer. FIATLESS_SOLANA_PROTOCOL_MAX=1 reads
// the protocol's maximum; by default a sixteenth of it, projected.
func TestABlockAtTheProtocolsMaximumIsReadInsideTheRun(t *testing.T) {
	testutil.Budget(t)
	if raceDetector {
		t.Skip("the race detector slows decoding several times over; the bound is measured without it")
	}
	count := protocolMaxTransactions / 16
	if os.Getenv("FIATLESS_SOLANA_PROTOCOL_MAX") == "1" {
		count = protocolMaxTransactions
	}
	node, served := amplifiedNode(t, count)
	source := testSource(t, solanaclient.NewRPC(node.URL, 0))
	// The fastest of up to three reads: a busy host slows a read, a slower reader slows them all.
	var projected time.Duration
	for read := 1; read <= 3; read++ {
		served.Store(0)
		started := time.Now()
		kept, grown, err := readAsTheScannerDoes(t, source, 100)
		elapsed := time.Since(started)
		if err != nil || len(kept) != count {
			t.Fatalf("read %d of %d transactions: %v", len(kept), count, err)
		}
		took := elapsed * time.Duration(protocolMaxTransactions) / time.Duration(count)
		if read == 1 || took < projected {
			projected = took
		}
		t.Logf("%d transactions, %d MiB answered: read and decoded in %s, live heap grew %d MiB; the protocol's %d "+
			"transactions (%d MiB) project to %s against the %s run and the %s a read may take",
			count, served.Load()>>20, elapsed.Round(time.Millisecond), grown>>20, protocolMaxTransactions,
			served.Load()*int64(protocolMaxTransactions)/int64(count)>>20, took.Round(time.Millisecond), solanaRun,
			solanaReadBound)
		// What is kept is a fee event per transaction, about 4 KB; the answer is about 67 KB per transaction.
		if limit := uint64(count)*6<<10 + 8<<20; grown > limit {
			t.Errorf("the live heap grew %d MiB, past %d MiB: the answer, not what is kept, is held", grown>>20, limit>>20)
		}
		// The scanner keeps a block's transactions and effects up to the source's foreground budget.
		weight := 0
		for _, decoded := range kept {
			weight++
			for _, event := range decoded.Events {
				weight += len(event.Effects)
			}
		}
		if budget, _ := source.ForegroundBudget(); weight*(protocolMaxTransactions/count) > budget {
			t.Errorf("the protocol's maximum keeps %d transactions and effects, past the %d the scanner keeps of a block",
				weight*(protocolMaxTransactions/count), budget)
		}
		if projected <= solanaReadBound*3/4 || count == protocolMaxTransactions {
			break
		}
	}
	if projected > solanaReadBound*3/4 {
		t.Errorf("the protocol's maximum projects to %s, past three quarters of the %s a read may take", projected,
			solanaReadBound)
	}
}

// 1,000 transactions of 5,000 balance changes each: no valid block, so the scanner's budget must not hold it.
func TestTheForegroundBudgetRefusesAHostileBlock(t *testing.T) {
	budget, refusal := (&RPCSource{}).ForegroundBudget()
	if budget >= 1000*(1+5000) || refusal != "solana_node_response_too_large" {
		t.Fatalf("a hostile block fits the budget of %d transactions and effects, refused as %q", budget, refusal)
	}
}
