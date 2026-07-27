package bitcoin

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"fiatless/internal/models"
	"fiatless/internal/walletsync"
	"fiatless/pkg/services/esplora"

	"github.com/google/uuid"
)

const (
	ours  = "bc1qourwalletaddress0000000000000000000000"
	other = "bc1qsomeoneelse00000000000000000000000000"
)

type stubLister struct {
	pages [][]esplora.Transaction
	calls []string
	err   error
}

func (s *stubLister) ListAddressTransactions(
	_ context.Context, _, lastSeen string,
) ([]esplora.Transaction, error) {
	s.calls = append(s.calls, lastSeen)
	if s.err != nil {
		return nil, s.err
	}
	if len(s.pages) == 0 {
		return nil, nil
	}
	page := s.pages[0]
	s.pages = s.pages[1:]
	return page, nil
}

func newTestSource(t *testing.T, lister AddressLister) *Source {
	t.Helper()
	// The constructor refuses a nil client, correctly — a source that cannot
	// fetch is a source that reports every wallet as empty. Tests that only
	// exercise the pure movement arithmetic still need a non-nil one.
	if lister == nil {
		lister = &stubLister{}
	}
	source, err := NewSource(
		uuid.New(), uuid.New(),
		func() ([]string, error) { return []string{ours}, nil },
		lister, Config{},
	)
	if err != nil {
		t.Fatalf("build the source: %v", err)
	}
	return source
}

func testJob(source *Source) walletsync.StreamJob {
	return walletsync.StreamJob{
		Stream: StreamBitcoinAddress, WalletAddress: ours,
		TokenID: source.nativeTokenID, TokenDecimals: bitcoinDecimals,
	}
}

func confirmed(txid string, vin []esplora.Vin, vout []esplora.Vout, fee int64) esplora.Transaction {
	return esplora.Transaction{
		TxID: txid, Vin: vin, Vout: vout, Fee: fee,
		Status: esplora.Status{Confirmed: true, BlockHeight: 100, BlockTime: 1_700_000_000},
	}
}

func spend(address string, value int64) esplora.Vin {
	return esplora.Vin{
		TxID: strings.Repeat("aa", 32), Vout: 0,
		Prevout: &esplora.Vout{ScriptPubKeyAddress: address, Value: value},
	}
}

func pay(address string, value int64) esplora.Vout {
	return esplora.Vout{ScriptPubKeyAddress: address, Value: value}
}

// TestASpendWithChangeNetsToTheAmountThatLeft is the property that makes this a
// UTXO source rather than an account one.
//
// A Bitcoin transaction routinely spends an address's coins AND pays change back
// to the same address. Counting only the credit would overstate the balance by
// the amount spent; counting only the debit would understate it by the change.
// Both errors are the whole amount, not a rounding.
func TestASpendWithChangeNetsToTheAmountThatLeft(t *testing.T) {
	source := newTestSource(t, nil)
	// Spend 1.0 BTC of ours, pay 0.3 to someone else, take 0.69 back as change.
	// Net for us: 0.69 - 1.0 = -0.31 BTC. The missing 0.01 is the fee.
	transaction := confirmed("aa"+strings.Repeat("11", 31),
		[]esplora.Vin{spend(ours, 100_000_000)},
		[]esplora.Vout{pay(other, 30_000_000), pay(ours, 69_000_000)},
		1_000_000,
	)

	movement, ok, err := source.movement(testJob(source), transaction)
	if err != nil || !ok {
		t.Fatalf("movement: ok=%t err=%v", ok, err)
	}
	if got := movement.Amount.String(); got != "-0.31" {
		t.Fatalf("net movement = %s, want -0.31", got)
	}
	if movement.Type != models.TransactionTypeWithdraw {
		t.Fatalf("type = %v, want withdraw", movement.Type)
	}
	// The fee is ours because we funded the inputs.
	if got := movement.Fee.String(); got != "0.01" {
		t.Fatalf("fee = %s, want 0.01", got)
	}
}

// TestAReceiptDoesNotChargeUsThePayersFee covers the other direction.
//
// On a transaction where our address only RECEIVED, the fee was paid by whoever
// funded the inputs. Recording it against us would charge a payee for their
// payer's costs, and would do it silently.
func TestAReceiptDoesNotChargeUsThePayersFee(t *testing.T) {
	source := newTestSource(t, nil)
	transaction := confirmed("bb"+strings.Repeat("22", 31),
		[]esplora.Vin{spend(other, 100_000_000)},
		[]esplora.Vout{pay(ours, 50_000_000), pay(other, 49_000_000)},
		1_000_000,
	)

	movement, ok, err := source.movement(testJob(source), transaction)
	if err != nil || !ok {
		t.Fatalf("movement: ok=%t err=%v", ok, err)
	}
	if got := movement.Amount.String(); got != "0.5" {
		t.Fatalf("net movement = %s, want 0.5", got)
	}
	if movement.Type != models.TransactionTypeDeposit {
		t.Fatalf("type = %v, want deposit", movement.Type)
	}
	if !movement.Fee.IsZero() {
		t.Fatalf("fee = %s, want zero on a pure receipt", movement.Fee)
	}
}

// TestATransactionThatDoesNotTouchUsProducesNothing.
//
// An address's history can include a transaction because of a sibling output.
// Emitting a zero movement for it would put a ledger row where no money moved.
func TestATransactionThatDoesNotTouchUsProducesNothing(t *testing.T) {
	source := newTestSource(t, nil)
	transaction := confirmed("cc"+strings.Repeat("33", 31),
		[]esplora.Vin{spend(other, 10_000)},
		[]esplora.Vout{pay(other, 9_000)},
		1_000,
	)
	if _, ok, err := source.movement(testJob(source), transaction); ok || err != nil {
		t.Fatalf("an untouched address produced a movement: ok=%t err=%v", ok, err)
	}
}

// TestASelfTransferNetsToZeroAndIsDropped.
//
// Consolidating our own coins back to the same address moves no value for that
// address — only the fee leaves, and the fee is recorded on the transaction, not
// as a balance movement.
func TestASelfTransferNetsToZeroAndIsDropped(t *testing.T) {
	source := newTestSource(t, nil)
	transaction := confirmed("dd"+strings.Repeat("44", 31),
		[]esplora.Vin{spend(ours, 50_000)},
		[]esplora.Vout{pay(ours, 50_000)},
		0,
	)
	if _, ok, _ := source.movement(testJob(source), transaction); ok {
		t.Fatal("a net-zero self transfer produced a movement")
	}
}

// TestACoinbaseCreditsWithoutAPhantomDebit.
//
// A coinbase input has no prevout at all. Treating its absence as an error would
// refuse every block reward; treating it as a spend of ours would invent a debit.
func TestACoinbaseCreditsWithoutAPhantomDebit(t *testing.T) {
	source := newTestSource(t, nil)
	transaction := confirmed("ee"+strings.Repeat("55", 31),
		[]esplora.Vin{{IsCoinbase: true}},
		[]esplora.Vout{pay(ours, 312_500_000)},
		0,
	)
	movement, ok, err := source.movement(testJob(source), transaction)
	if err != nil || !ok {
		t.Fatalf("coinbase movement: ok=%t err=%v", ok, err)
	}
	if got := movement.Amount.String(); got != "3.125" {
		t.Fatalf("coinbase credit = %s, want 3.125", got)
	}
	if movement.Type != models.TransactionTypeDeposit {
		t.Fatalf("type = %v, want deposit", movement.Type)
	}
}

// TestAddressesAreNotCaseFolded is the failure mode that has cost this project
// the most time, asserted here before it can happen again.
//
// bech32 and base58check are case-significant. A source that folded would match
// no output at all and report a funded wallet as empty.
func TestAddressesAreNotCaseFolded(t *testing.T) {
	source := newTestSource(t, nil)
	job := testJob(source)
	// The SAME address in a different case is a different string, and must not
	// match. This is the honest behaviour: the ledger stores one spelling.
	transaction := confirmed("ff"+strings.Repeat("66", 31),
		nil, []esplora.Vout{pay(strings.ToUpper(ours), 10_000)}, 0)
	if _, ok, _ := source.movement(job, transaction); ok {
		t.Fatal("an address matched a differently-cased spelling")
	}

	jobs, err := source.Jobs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].WalletAddress != ours {
		t.Fatalf("Jobs folded or dropped the address: %+v", jobs)
	}
}

// TestSatoshiPrecisionSurvivesLargeAmounts.
//
// The whole supply in satoshis exceeds float64's exact-integer range, so any
// float step in the conversion loses satoshis on large amounts. This pins the
// integer path.
func TestSatoshiPrecisionSurvivesLargeAmounts(t *testing.T) {
	source := newTestSource(t, nil)
	// 20,999,999.99999999 BTC — one satoshi under the supply, and a value a
	// float64 cannot hold exactly.
	const nearSupply = int64(2_099_999_999_999_999)
	transaction := confirmed("ab"+strings.Repeat("77", 31),
		nil, []esplora.Vout{pay(ours, nearSupply)}, 0)

	movement, ok, err := source.movement(testJob(source), transaction)
	if err != nil || !ok {
		t.Fatalf("movement: ok=%t err=%v", ok, err)
	}
	if got := movement.Amount.String(); got != "20999999.99999999" {
		t.Fatalf("amount = %s, want 20999999.99999999 exactly", got)
	}
}

// TestTheHighWaterIsTheNewestTransaction, not the last one walked.
//
// Esplora returns NEWEST FIRST and pages BACKWARDS. So "the last transaction I
// walked" is the OLDEST, and a cursor set to it asks next time for history older
// still. This test previously asserted exactly that, and passed — the fixture
// encoded the same misunderstanding as the code. The consequence is in
// TestNewDepositsAreSeenAfterTheBackfillCompletes below.
func TestTheHighWaterIsTheNewestTransaction(t *testing.T) {
	newest := confirmed("11"+strings.Repeat("aa", 31), nil,
		[]esplora.Vout{pay(ours, 1_000)}, 0)
	oldest := confirmed("22"+strings.Repeat("bb", 31), nil,
		[]esplora.Vout{pay(ours, 2_000)}, 0)
	lister := &stubLister{pages: [][]esplora.Transaction{{newest, oldest}}}
	source := newTestSource(t, lister)

	result, err := source.FetchWindow(context.Background(), testJob(source), walletsync.Cursor{})
	if err != nil {
		t.Fatalf("FetchWindow: %v", err)
	}
	if len(result.Movements) != 2 {
		t.Fatalf("movements = %d, want 2", len(result.Movements))
	}
	if result.Next.LastTxID == nil || *result.Next.LastTxID != newest.TxID {
		t.Fatalf("high-water = %v, want the NEWEST transaction %s",
			result.Next.LastTxID, newest.TxID)
	}
	// A completed walk carries no in-progress token.
	if result.Next.LastPageToken != nil {
		t.Fatalf("a completed walk left a drain token %v", *result.Next.LastPageToken)
	}
	// A short page means caught up.
	if !result.Done {
		t.Fatal("a short page did not report Done")
	}
	if len(lister.calls) != 1 || lister.calls[0] != "" {
		t.Fatalf("unexpected pagination calls: %v", lister.calls)
	}
}

// TestNewDepositsAreSeenAfterTheBackfillCompletes is the defect this cursor
// design exists to prevent.
//
// With the resume point set to the oldest transaction walked, the second poll
// asks Esplora for history OLDER than the oldest — which is empty, forever. The
// backfill would complete once and the wallet would never record another deposit,
// with no error, no stalled cursor, and nothing to alert on.
func TestNewDepositsAreSeenAfterTheBackfillCompletes(t *testing.T) {
	newest := confirmed("11"+strings.Repeat("aa", 31), nil,
		[]esplora.Vout{pay(ours, 1_000)}, 0)
	oldest := confirmed("22"+strings.Repeat("bb", 31), nil,
		[]esplora.Vout{pay(ours, 2_000)}, 0)
	lister := &stubLister{pages: [][]esplora.Transaction{{newest, oldest}}}
	source := newTestSource(t, lister)

	first, err := source.FetchWindow(context.Background(), testJob(source), walletsync.Cursor{})
	if err != nil {
		t.Fatalf("backfill: %v", err)
	}

	// A new deposit arrives above everything already recorded.
	fresh := confirmed("33"+strings.Repeat("cc", 31), nil,
		[]esplora.Vout{pay(ours, 5_000)}, 0)
	lister.pages = [][]esplora.Transaction{{fresh, newest, oldest}}
	lister.calls = nil

	second, err := source.FetchWindow(context.Background(), testJob(source), first.Next)
	if err != nil {
		t.Fatalf("second poll: %v", err)
	}
	if len(second.Movements) != 1 {
		t.Fatalf("movements = %d, want only the new deposit", len(second.Movements))
	}
	if second.Movements[0].TxID != fresh.TxID {
		t.Fatalf("recorded %s, want the new deposit %s",
			second.Movements[0].TxID, fresh.TxID)
	}
	// The walk must start from the TOP, not from the previous run's oldest.
	if len(lister.calls) != 1 || lister.calls[0] != "" {
		t.Fatalf("the second poll resumed from %v instead of the top", lister.calls)
	}
	if second.Next.LastTxID == nil || *second.Next.LastTxID != fresh.TxID {
		t.Fatalf("high-water = %v, want %s", second.Next.LastTxID, fresh.TxID)
	}
}

// TestAPartialWalkHoldsBackTheHighWater. The page budget can cut a backfill
// short. Promoting the newest transaction then would put the high-water above
// history that has not been read, and the next run — starting from the top and
// stopping at the high-water — would stop immediately and never collect the tail.
func TestAPartialWalkHoldsBackTheHighWater(t *testing.T) {
	full := make([]esplora.Transaction, 0, esploraPageSize)
	for i := 0; i < esploraPageSize; i++ {
		full = append(full, confirmed(
			fmt.Sprintf("%02x", i)+strings.Repeat("aa", 31), nil,
			[]esplora.Vout{pay(ours, 1_000)}, 0))
	}
	lister := &stubLister{pages: [][]esplora.Transaction{full, full}}
	source := newTestSource(t, lister)
	source.config.MaxPagesPerRun = 1

	result, err := source.FetchWindow(context.Background(), testJob(source), walletsync.Cursor{})
	if err != nil {
		t.Fatalf("FetchWindow: %v", err)
	}
	if result.Done {
		t.Fatal("a full page with the budget spent is not caught up")
	}
	if result.Next.LastTxID != nil {
		t.Fatalf("a partial walk promoted the high-water to %v", *result.Next.LastTxID)
	}
	if result.Next.LastPageToken == nil {
		t.Fatal("a partial walk recorded no resume position")
	}
	// The token carries both halves: where to resume, and the newest held back.
	if !strings.Contains(*result.Next.LastPageToken, full[0].TxID) ||
		!strings.Contains(*result.Next.LastPageToken, full[len(full)-1].TxID) {
		t.Fatalf("drain token %q does not carry both positions", *result.Next.LastPageToken)
	}
}

// TestUnconfirmedTransactionsAreNeverRecorded.
//
// History sync writes are not conditional on a later re-check, so an
// unconfirmed transaction that is later dropped would leave a credit with no
// chain behind it.
func TestUnconfirmedTransactionsAreNeverRecorded(t *testing.T) {
	pending := esplora.Transaction{
		TxID:   "99" + strings.Repeat("cc", 31),
		Vout:   []esplora.Vout{pay(ours, 500_000)},
		Status: esplora.Status{Confirmed: false},
	}
	lister := &stubLister{pages: [][]esplora.Transaction{{pending}}}
	source := newTestSource(t, lister)

	result, err := source.FetchWindow(context.Background(), testJob(source), walletsync.Cursor{})
	if err != nil {
		t.Fatalf("FetchWindow: %v", err)
	}
	if len(result.Movements) != 0 {
		t.Fatalf("an unconfirmed transaction produced %d movements", len(result.Movements))
	}
}

// TestAFetchFailureIsNotAnEmptyWindow.
//
// Returning no movements on error would look identical to "this address has no
// history", and the engine would advance as if the wallet were caught up.
func TestAFetchFailureIsNotAnEmptyWindow(t *testing.T) {
	lister := &stubLister{err: errors.New("index unavailable")}
	source := newTestSource(t, lister)

	if _, err := source.FetchWindow(
		context.Background(), testJob(source), walletsync.Cursor{},
	); err == nil {
		t.Fatal("a failed fetch was reported as a successful empty window")
	}
}

// TestAForeignStreamIsRefused keeps a misrouted job from being served with
// Bitcoin semantics.
func TestAForeignStreamIsRefused(t *testing.T) {
	source := newTestSource(t, &stubLister{})
	job := testJob(source)
	job.Stream = walletsync.StreamEVMTokenTx
	if _, err := source.FetchWindow(
		context.Background(), job, walletsync.Cursor{},
	); err == nil {
		t.Fatal("an EVM token stream was served by the Bitcoin source")
	}
}
