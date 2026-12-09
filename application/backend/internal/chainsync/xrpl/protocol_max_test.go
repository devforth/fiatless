package xrpl

import (
	"context"
	"encoding/binary"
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

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	addresscodec "github.com/Peersyst/xrpl-go/address-codec"
)

const (
	// rippled's kOversizeMetaDataCap: past it a transaction fails tecOVERSIZE.
	maxAffectedNodes = 5200
	// The live XRPL run, and the most of its 90 s lease a ledger's read may take (scan.Config.ReadWithinLease).
	xrplRun       = 60 * time.Second
	xrplReadBound = 90*time.Second - 5*time.Second
)

func numberedAddress(index int) string {
	accountID := make([]byte, 20)
	binary.BigEndian.PutUint32(accountID[16:], uint32(index)+1)
	address, err := addresscodec.EncodeAccountIDToClassicAddress(accountID)
	if err != nil {
		panic(err)
	}
	return address
}

// An OfferCreate at the metadata cap: a third balances moved, a third offers consumed, a third full directories.
func oversizeTransaction(index int) string {
	var b strings.Builder
	hash := fmt.Sprintf("%064X", index+1)
	fmt.Fprintf(&b, `{"hash":%q,"tx_json":{"Account":%q,"Fee":"12","Flags":0,"Sequence":%d,`+
		`"TakerGets":"1000000000","TakerPays":{"currency":"USD","issuer":%q,"value":"1000"},`+
		`"TransactionType":"OfferCreate"},"meta":{"TransactionIndex":%d,"TransactionResult":"tesSUCCESS",`+
		`"AffectedNodes":[`, hash, numberedAddress(0), index, numberedAddress(1), index)
	indexes := strings.TrimSuffix(strings.Repeat(`"`+strings.Repeat("A", 64)+`",`, 32), ",")
	for node := 0; node < maxAffectedNodes; node++ {
		if node > 0 {
			b.WriteByte(',')
		}
		account := numberedAddress(node)
		ledgerIndex := fmt.Sprintf("%064X", node)
		switch node % 3 {
		case 0:
			fmt.Fprintf(&b, `{"ModifiedNode":{"FinalFields":{"Account":%q,"Balance":"%d","Flags":0,"OwnerCount":5,`+
				`"Sequence":10},"LedgerEntryType":"AccountRoot","LedgerIndex":%q,"PreviousFields":{"Balance":"%d",`+
				`"OwnerCount":6},"PreviousTxnID":%q,"PreviousTxnLgrSeq":90000000}}`,
				account, 50_000_000-node, ledgerIndex, 50_000_000, ledgerIndex)
		case 1:
			fmt.Fprintf(&b, `{"DeletedNode":{"FinalFields":{"Account":%q,"BookDirectory":%q,"BookNode":"0","Flags":0,`+
				`"OwnerNode":"0","PreviousTxnID":%q,"PreviousTxnLgrSeq":90000000,"Sequence":5,"TakerGets":"0",`+
				`"TakerPays":{"currency":"USD","issuer":%q,"value":"0"}},"LedgerEntryType":"Offer","LedgerIndex":%q,`+
				`"PreviousFields":{"TakerGets":"577","TakerPays":{"currency":"USD","issuer":%q,"value":"0.000577"}}}}`,
				account, ledgerIndex, ledgerIndex, numberedAddress(1), ledgerIndex, numberedAddress(1))
		default:
			fmt.Fprintf(&b, `{"ModifiedNode":{"FinalFields":{"Flags":0,"Indexes":[%s],"IndexNext":"0",`+
				`"IndexPrevious":"0","Owner":%q,"RootIndex":%q},"LedgerEntryType":"DirectoryNode","LedgerIndex":%q,`+
				`"PreviousFields":{"Indexes":[%s]}}}`, indexes, account, ledgerIndex, ledgerIndex, indexes)
		}
	}
	b.WriteString(`]}}`)
	return b.String()
}

// A node answering one ledger of count transactions at the metadata cap, without holding it or copying a body.
func oversizeLedgerNode(t *testing.T, position uint64, count int) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	type template struct {
		body                     []byte
		hashAt, indexAt, indexTo int
	}
	transactions := make([]template, 4)
	for index := range transactions {
		body := oversizeTransaction(index)
		indexAt := strings.Index(body, fmt.Sprintf(`"TransactionIndex":%d,`, index))
		transactions[index] = template{[]byte(body), strings.Index(body, fmt.Sprintf("%064X", index+1)), indexAt,
			indexAt + len(fmt.Sprintf(`"TransactionIndex":%d,`, index))}
	}
	served := new(atomic.Int64)
	hash := fmt.Sprintf("%064X", 0xabc)
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		write := func(part []byte) {
			written, _ := w.Write(part)
			served.Add(int64(written))
		}
		write([]byte(fmt.Sprintf(`{"result":{"ledger":{"close_time":800000000,"closed":true,"ledger_hash":%q,`+
			`"ledger_index":"%d","parent_hash":%q,"transaction_hash":%q,"transactions":[`, hash, position,
			fmt.Sprintf("%064X", 0xabb), strings.Repeat("AB", 32))))
		for index := 0; index < count; index++ {
			if index > 0 {
				write([]byte{','})
			}
			// Unique hashes and indexes: the four bodies differ only in them, and the source refuses a repeat.
			body := transactions[index%4]
			write(body.body[:body.hashAt])
			write([]byte(fmt.Sprintf("%064X", index+1)))
			write(body.body[body.hashAt+64 : body.indexAt])
			write([]byte(fmt.Sprintf(`"TransactionIndex":%d,`, index)))
			write(body.body[body.indexTo:])
		}
		write([]byte(fmt.Sprintf(`]},"ledger_hash":%q,"ledger_index":%d,"status":"success","validated":true}}`,
			hash, position)))
	}))
	t.Cleanup(node.Close)
	return node, served
}

// Set by race_detector_test.go.
var raceDetector bool

// Round 23's residual: about 50 transactions at the metadata cap passed the old 256 MiB read and wedged the
// scanner with no door. Streamed, a ledger of any count is read in memory that grows with what the decoder
// keeps. FIATLESS_XRPL_PROTOCOL_MAX=1 reads 200 of them; by default 20.
func TestALedgerOfTransactionsAtTheMetadataCapIsReadInBoundedMemory(t *testing.T) {
	readAtTheMetadataCap(t, false)
}

// The read's time per transaction is a wall-clock verdict, so the budget job measures it on a quiet host.
func TestALedgerOfTransactionsAtTheMetadataCapIsReadInsideTheRun(t *testing.T) {
	testutil.Budget(t)
	readAtTheMetadataCap(t, true)
}

func readAtTheMetadataCap(t *testing.T, timed bool) {
	t.Helper()
	if raceDetector {
		t.Skip("the race detector slows decoding several times over; the bound is measured without it")
	}
	count := 20
	if os.Getenv("FIATLESS_XRPL_PROTOCOL_MAX") == "1" {
		count = 200
	}
	const position = 90_000_001
	node, served := oversizeLedgerNode(t, position, count)
	source, err := NewSource(SourceConfig{URL: node.URL, Client: node.Client()})
	if err != nil {
		t.Fatal(err)
	}
	decoder, _ := testDecoder(t)
	// What a collection run here finds reachable: a concurrent mark counts what is allocated during it as live.
	live := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
	var collecting time.Duration
	retained := func() uint64 {
		started := time.Now()
		runtime.GC()
		collecting += time.Since(started)
		metrics.Read(live)
		return live[0].Value.Uint64()
	}
	base := retained()
	peak := base
	var kept []scan.DecodedTransaction
	effects := 0
	started := time.Now()
	header, err := source.Block(context.Background(), position, func(observation Observation) error {
		decoded, err := decoder.Decode(observation)
		if err != nil {
			return err
		}
		kept = append(kept, decoded)
		for _, event := range decoded.Events {
			effects += len(event.Effects)
		}
		peak = max(peak, retained())
		return nil
	})
	elapsed := time.Since(started) - collecting
	if err != nil || header.Position != position || len(kept) != count {
		t.Fatalf("read %d of %d transactions, header %+v: %v", len(kept), count, header, err)
	}
	grown := peak - min(peak, base)
	weight, _ := source.ForegroundBudget()
	t.Logf("%d transactions at the metadata cap, %d MiB answered, %d effects kept (weight %d of the scanner's %d): "+
		"read and decoded in %s, live heap grew %d MiB; %s per transaction against the %s run and the %s a read may take",
		count, served.Load()>>20, effects, count+effects, weight, elapsed.Round(time.Millisecond), grown>>20,
		(elapsed / time.Duration(count)).Round(time.Microsecond), xrplRun, xrplReadBound)
	if count+effects > weight {
		t.Errorf("the ledger weighs %d, past the scanner's foreground budget of %d", count+effects, weight)
	}
	// What is kept is each transaction's 1,733 balance changes, about 300 bytes each, beside the one being read.
	if limit := uint64(effects)*600 + uint64(served.Load())/uint64(count) + 8<<20; grown > limit {
		t.Errorf("the live heap grew %d MiB, past %d MiB: the answer, not what is kept, is held", grown>>20, limit>>20)
	}
	// No ledger holds 500 of them: fee escalation and rippled's own apply time stop it far short.
	if perTransaction := elapsed / time.Duration(count); timed && perTransaction > xrplReadBound/500 {
		t.Errorf("%s per transaction at the metadata cap: 500 of them would not fit the %s a read may take",
			perTransaction, xrplReadBound)
	}
}

// The scanner keeps a ledger's decoded transactions to its end: its foreground budget must hold the protocol-max read's
// 200 transactions at the metadata cap and refuse round 30's hostile ledger, 200 transactions of 5,000 balances each.
func TestTheForegroundBudgetHoldsTheLargestLedgerAndRefusesAHostileOne(t *testing.T) {
	weight, refusal := (&Source{}).ForegroundBudget()
	if refusal != "xrpl_ledger_too_large" {
		t.Fatalf("the refusal is named %q", refusal)
	}
	node, _ := oversizeLedgerNode(t, 90_000_001, 1)
	source, err := NewSource(SourceConfig{URL: node.URL, Client: node.Client()})
	if err != nil {
		t.Fatal(err)
	}
	decoder, _ := testDecoder(t)
	perTransaction := 0
	if _, err := source.Block(context.Background(), 90_000_001, func(observation Observation) error {
		decoded, err := decoder.Decode(observation)
		perTransaction++
		for _, event := range decoded.Events {
			perTransaction += len(event.Effects)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if largest := 200 * perTransaction; largest > weight {
		t.Errorf("200 transactions at the metadata cap weigh %d, past the budget %d", largest, weight)
	}
	if hostile := 200 * (1 + 5000 + 1); hostile <= weight {
		t.Errorf("the hostile ledger's weight %d fits the budget %d", hostile, weight)
	}
}
