package solana

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	solanago "github.com/gagliardetto/solana-go"
	solanarpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/google/uuid"

	"fiatless/internal/models"
	"fiatless/internal/walletsync"
)

// key builds a deterministic 32-byte pubkey. Seed 0 is the all-zero key, which
// is the System Program and a legitimate account key on every SOL transfer.
func key(seed byte) solanago.PublicKey {
	var pubkey solanago.PublicKey
	for i := range pubkey {
		pubkey[i] = seed
	}
	return pubkey
}

func signature(seed byte) solanago.Signature {
	var sig solanago.Signature
	for i := range sig {
		sig[i] = seed
	}
	return sig
}

var (
	ours  = key(7).String()
	other = key(9).String()
)

// txSpec describes one getTransaction response. Balances are lamports and are
// indexed by staticKeys ++ writable ++ readonly — the space the runtime uses.
type txSpec struct {
	staticKeys []solanago.PublicKey
	writable   []solanago.PublicKey
	readonly   []solanago.PublicKey
	pre        []uint64
	post       []uint64
	fee        uint64
	failed     bool
}

func buildResult(t *testing.T, spec txSpec) *solanarpc.GetTransactionResult {
	t.Helper()
	transaction := &solanago.Transaction{
		Signatures: []solanago.Signature{signature(1)},
		Message: solanago.Message{
			AccountKeys: spec.staticKeys,
			Header:      solanago.MessageHeader{NumRequiredSignatures: 1},
		},
	}
	// The envelope's fields are unexported; JSON is its only public constructor,
	// and it is exactly how the RPC client fills one in.
	encoded, err := json.Marshal(transaction)
	if err != nil {
		t.Fatalf("marshal transaction: %v", err)
	}
	envelope := new(solanarpc.TransactionResultEnvelope)
	if err := json.Unmarshal(encoded, envelope); err != nil {
		t.Fatalf("build transaction envelope: %v", err)
	}
	meta := &solanarpc.TransactionMeta{
		Fee:          spec.fee,
		PreBalances:  spec.pre,
		PostBalances: spec.post,
		LoadedAddresses: solanarpc.LoadedAddresses{
			Writable: spec.writable, ReadOnly: spec.readonly,
		},
	}
	if spec.failed {
		meta.Err = map[string]any{"InstructionError": []any{float64(0), "Custom"}}
	}
	blockTime := solanago.UnixTimeSeconds(1_700_000_000)
	return &solanarpc.GetTransactionResult{
		Slot: 200, BlockTime: &blockTime, Transaction: envelope, Meta: meta,
	}
}

type stubRPC struct {
	pages    [][]*solanarpc.TransactionSignature
	listOpts []solanarpc.GetSignaturesForAddressOpts
	getOpts  []solanarpc.GetTransactionOpts
	results  map[solanago.Signature]*solanarpc.GetTransactionResult
	listErr  error
	getErr   error
}

func (s *stubRPC) GetSignaturesForAddressWithOpts(
	_ context.Context, _ solanago.PublicKey, opts *solanarpc.GetSignaturesForAddressOpts,
) ([]*solanarpc.TransactionSignature, error) {
	s.listOpts = append(s.listOpts, *opts)
	if s.listErr != nil {
		return nil, s.listErr
	}
	if len(s.pages) == 0 {
		return nil, nil
	}
	page := s.pages[0]
	s.pages = s.pages[1:]
	return page, nil
}

func (s *stubRPC) GetTransaction(
	_ context.Context, sig solanago.Signature, opts *solanarpc.GetTransactionOpts,
) (*solanarpc.GetTransactionResult, error) {
	if opts != nil {
		s.getOpts = append(s.getOpts, *opts)
	}
	if s.getErr != nil {
		return nil, s.getErr
	}
	result, ok := s.results[sig]
	if !ok {
		return nil, solanarpc.ErrNotFound
	}
	return result, nil
}

func finalized(seed byte) *solanarpc.TransactionSignature {
	return &solanarpc.TransactionSignature{
		Signature:          signature(seed),
		ConfirmationStatus: solanarpc.ConfirmationStatusFinalized,
	}
}

func newTestSource(t *testing.T, client History, config Config) *Source {
	t.Helper()
	if client == nil {
		client = &stubRPC{}
	}
	source, err := NewSource(
		uuid.New(), uuid.New(),
		func() ([]string, error) { return []string{ours}, nil },
		client, config,
	)
	if err != nil {
		t.Fatalf("build the source: %v", err)
	}
	return source
}

func testJob(source *Source) walletsync.StreamJob {
	return walletsync.StreamJob{
		Stream: StreamSolanaAccount, WalletAddress: ours,
		TokenID: source.nativeTokenID, TokenDecimals: nativeDecimals,
	}
}

// oneMovement runs a single-signature window and returns the movement it made.
func oneMovement(t *testing.T, spec txSpec, job walletsync.StreamJob) (walletsync.Movement, bool) {
	t.Helper()
	sig := signature(0x31)
	client := &stubRPC{
		pages:   [][]*solanarpc.TransactionSignature{{finalized(0x31)}},
		results: map[solanago.Signature]*solanarpc.GetTransactionResult{sig: buildResult(t, spec)},
	}
	source := newTestSource(t, client, Config{PageSize: 10})
	if job.WalletAddress == "" {
		job = testJob(source)
	} else {
		job.TokenID = source.nativeTokenID
	}
	result, err := source.FetchWindow(context.Background(), job, walletsync.Cursor{})
	if err != nil {
		t.Fatalf("FetchWindow: %v", err)
	}
	if len(result.Movements) == 0 {
		return walletsync.Movement{}, false
	}
	if len(result.Movements) != 1 {
		t.Fatalf("movements = %d, want at most 1", len(result.Movements))
	}
	return result.Movements[0], true
}

// TestTheFeePayersAmountIsItsWholeBalanceChange pins the amount derivation.
//
// When the wallet is the fee payer, the runtime has ALREADY taken the fee out of
// the balance it recorded. The ledger balance is SUM(amount), so the amount must
// be that whole delta: adding the fee back (or subtracting it again) puts the
// wallet's balance exactly one fee away from the chain's, silently, on every
// transaction it ever sent.
func TestTheFeePayersAmountIsItsWholeBalanceChange(t *testing.T) {
	movement, ok := oneMovement(t, txSpec{
		staticKeys: []solanago.PublicKey{key(7), key(9)},
		pre:        []uint64{10_000_000_000, 0},
		post:       []uint64{7_999_995_000, 2_000_000_000},
		fee:        5_000,
	}, walletsync.StreamJob{})
	if !ok {
		t.Fatal("a fee payer's spend produced no movement")
	}
	if got := movement.Amount.String(); got != "-2.000005" {
		t.Fatalf("amount = %s, want -2.000005 (the 2 SOL sent plus the fee it paid)", got)
	}
	if got := movement.Fee.String(); got != "0.000005" {
		t.Fatalf("fee = %s, want 0.000005", got)
	}
	if movement.Type != models.TransactionTypeWithdraw {
		t.Fatalf("type = %v, want withdraw", movement.Type)
	}
	if movement.TxID != signature(0x31).String() {
		t.Fatalf("tx id = %q, want the base58 signature the live scanner writes", movement.TxID)
	}
}

// TestAReceiverIsNotChargedThePayersFee is the other direction: the fee belongs
// to account 0 and to nobody else.
func TestAReceiverIsNotChargedThePayersFee(t *testing.T) {
	movement, ok := oneMovement(t, txSpec{
		staticKeys: []solanago.PublicKey{key(9), key(7)},
		pre:        []uint64{10_000_000_000, 0},
		post:       []uint64{7_999_995_000, 2_000_000_000},
		fee:        5_000,
	}, walletsync.StreamJob{})
	if !ok {
		t.Fatal("a deposit produced no movement")
	}
	if got := movement.Amount.String(); got != "2" {
		t.Fatalf("amount = %s, want 2", got)
	}
	if !movement.Fee.IsZero() {
		t.Fatalf("fee = %s, want zero on a wallet that did not pay it", movement.Fee)
	}
	if movement.Type != models.TransactionTypeDeposit {
		t.Fatalf("type = %v, want deposit", movement.Type)
	}
}

// TestAFailedTransactionStillDebitsTheFee.
//
// Solana rolls a failed transaction back except for the fee, which is charged
// anyway. Skipping failed transactions — the intuitive thing — would overstate
// every wallet that ever submitted one, by real lamports that really left.
// Nothing here special-cases failure: the delta arithmetic already yields
// exactly the fee and nothing else.
func TestAFailedTransactionStillDebitsTheFee(t *testing.T) {
	movement, ok := oneMovement(t, txSpec{
		staticKeys: []solanago.PublicKey{key(7), key(9)},
		pre:        []uint64{10_000_000_000, 5_000_000_000},
		post:       []uint64{9_999_995_000, 5_000_000_000},
		fee:        5_000,
		failed:     true,
	}, walletsync.StreamJob{})
	if !ok {
		t.Fatal("a failed transaction dropped the fee it really charged")
	}
	if got := movement.Amount.String(); got != "-0.000005" {
		t.Fatalf("amount = %s, want -0.000005", got)
	}
	if movement.Type != models.TransactionTypeWithdraw {
		t.Fatalf("type = %v, want withdraw", movement.Type)
	}
}

// TestALookupTableAccountIsReadAtItsOwnIndex is the correctness point of the
// whole source.
//
// A v0 transaction resolves extra accounts from address lookup tables, and the
// runtime appends them to the static keys — WRITABLE FIRST, then readonly —
// before recording the balance arrays. Indexing those arrays with the static
// keys alone attributes a lookup-table account's delta to the wrong address;
// getting the writable/readonly order backwards does the same. Here the wallet
// is the loaded writable account and the readonly slot below it moved a
// different amount, so either mistake produces a different number or an error.
func TestALookupTableAccountIsReadAtItsOwnIndex(t *testing.T) {
	movement, ok := oneMovement(t, txSpec{
		staticKeys: []solanago.PublicKey{key(9), key(0)}, // payer, System Program
		writable:   []solanago.PublicKey{key(7)},         // ours, index 2
		readonly:   []solanago.PublicKey{key(11)},        // index 3
		pre:        []uint64{10_000_000_000, 1, 0, 0},
		post:       []uint64{4_999_995_000, 1, 5_000_000_000, 7_000_000_000},
		fee:        5_000,
	}, walletsync.StreamJob{})
	if !ok {
		t.Fatal("a lookup-table account's deposit was not seen")
	}
	if got := movement.Amount.String(); got != "5" {
		t.Fatalf("amount = %s, want 5 (index 2, the loaded WRITABLE slot)", got)
	}
	if !movement.Fee.IsZero() {
		t.Fatalf("fee = %s, want zero: index 2 is not the fee payer", movement.Fee)
	}
}

// TestTheSystemProgramDoesNotWedgeTheLane.
//
// "11111111111111111111111111111111" is the all-zero pubkey and the System
// Program, and it is an account key on every SOL transfer. A previous agent's
// address normalisation rejected it as invalid, which failed the decode of every
// transfer and stopped the lane. Its delta is zero, so it needs no handling at
// all — only the absence of a validity check it would fail.
func TestTheSystemProgramDoesNotWedgeTheLane(t *testing.T) {
	if key(0).String() != "11111111111111111111111111111111" {
		t.Fatalf("the all-zero key spells %q", key(0).String())
	}
	movement, ok := oneMovement(t, txSpec{
		staticKeys: []solanago.PublicKey{key(9), key(7), key(0)},
		pre:        []uint64{10_000_000_000, 0, 1},
		post:       []uint64{8_999_995_000, 1_000_000_000, 1},
		fee:        5_000,
	}, walletsync.StreamJob{})
	if !ok {
		t.Fatal("a transfer carrying the System Program produced no movement")
	}
	if got := movement.Amount.String(); got != "1" {
		t.Fatalf("amount = %s, want 1", got)
	}
}

// TestAddressesAreNotCaseFolded is the failure mode that has cost this project
// the most time.
//
// base58 is case-significant: "aB" and "Ab" are two unrelated 32-byte keys, not
// two spellings of one. A case-insensitive comparison therefore does not merely
// fail to match — it matches the WRONG account and credits its balance change to
// this wallet. The account keys below are compared against a case variant of the
// wallet address, which must not match.
//
// The comparison is exercised through movement directly, on purpose: FetchWindow
// parses the wallet address first and would reject the variant before the
// comparison ever ran, which would make this assertion pass no matter what the
// comparison did.
func TestAddressesAreNotCaseFolded(t *testing.T) {
	source := newTestSource(t, nil, Config{})
	jobs, err := source.Jobs(context.Background())
	if err != nil {
		t.Fatalf("Jobs: %v", err)
	}
	if len(jobs) != 1 || jobs[0].WalletAddress != ours {
		t.Fatalf("Jobs folded or dropped the address: %+v", jobs)
	}

	folded, err := NewSource(uuid.New(), uuid.New(),
		func() ([]string, error) { return []string{strings.ToLower(ours)}, nil },
		&stubRPC{}, Config{})
	if err != nil {
		t.Fatalf("build the source: %v", err)
	}
	if _, err := folded.Jobs(context.Background()); err == nil {
		t.Fatal("a case-folded wallet address was accepted; its stream would sync nothing")
	}

	variant := strings.ToUpper(ours)
	if variant == ours {
		t.Fatalf("test address %q has no case variant to fold", ours)
	}
	client := &stubRPC{
		results: map[solanago.Signature]*solanarpc.GetTransactionResult{
			signature(0x31): buildResult(t, txSpec{
				staticKeys: []solanago.PublicKey{key(7)},
				pre:        []uint64{0}, post: []uint64{1_000_000_000},
			}),
		},
	}
	mismatched := newTestSource(t, client, Config{})
	job := testJob(mismatched)
	job.WalletAddress = variant
	_, ok, err := mismatched.movement(context.Background(), job, finalized(0x31))
	if ok {
		t.Fatal("a case variant matched an account key; another key's money would be credited here")
	}
	if err == nil {
		t.Fatal("an unmatched wallet address produced a silent empty window")
	}
}

// TestTheHighWaterMarkWaitsForTheWalkToReachTheBottom is the pagination
// invariant.
//
// getSignaturesForAddress is newest-first. Committing the newest signature as
// the cursor before the backward walk has finished would make the next run's
// "until" stop at it immediately — every older transaction below the unfinished
// walk would be skipped, once, permanently, with no error. So the high-water
// mark is promoted only on Done; until then it stays put and the walk's position
// rides in the page token.
func TestTheHighWaterMarkWaitsForTheWalkToReachTheBottom(t *testing.T) {
	newest, middle, oldest := finalized(0x41), finalized(0x42), finalized(0x43)
	results := map[solanago.Signature]*solanarpc.GetTransactionResult{}
	for _, seed := range []byte{0x41, 0x42, 0x43} {
		results[signature(seed)] = buildResult(t, txSpec{
			staticKeys: []solanago.PublicKey{key(9), key(7)},
			pre:        []uint64{10_000_000_000, 0},
			post:       []uint64{8_999_995_000, 1_000_000_000},
			fee:        5_000,
		})
	}
	client := &stubRPC{
		pages: [][]*solanarpc.TransactionSignature{
			{newest, middle}, // a full page: the walk is not at the bottom
			{oldest},         // short page: bottom reached
		},
		results: results,
	}
	// One page per window forces the drain across two FetchWindow calls, which is
	// exactly what a long history does to a real backfill.
	source := newTestSource(t, client, Config{PageSize: 2, MaxPagesPerRun: 1})

	first, err := source.FetchWindow(context.Background(), testJob(source), walletsync.Cursor{})
	if err != nil {
		t.Fatalf("FetchWindow: %v", err)
	}
	if first.Done {
		t.Fatal("a full page reported the stream caught up")
	}
	if first.Next.LastTxID != nil {
		t.Fatalf("the cursor advanced to %q mid-walk; everything older would be skipped",
			*first.Next.LastTxID)
	}
	if first.Next.LastPageToken == nil ||
		!strings.HasPrefix(*first.Next.LastPageToken, middle.Signature.String()+"|") {
		t.Fatalf("page token = %v, want the walk to resume below %s",
			first.Next.LastPageToken, middle.Signature)
	}

	second, err := source.FetchWindow(context.Background(), testJob(source), first.Next)
	if err != nil {
		t.Fatalf("FetchWindow: %v", err)
	}
	if !second.Done {
		t.Fatal("a short page did not report the stream caught up")
	}
	if second.Next.LastTxID == nil || *second.Next.LastTxID != newest.Signature.String() {
		t.Fatalf("committed cursor = %v, want the NEWEST signature of the whole walk %s",
			second.Next.LastTxID, newest.Signature)
	}
	// The second window resumed below the first one instead of re-reading the top.
	if got := client.listOpts[1].Before; got != middle.Signature {
		t.Fatalf("second page asked before %s, want %s", got, middle.Signature)
	}
	if len(first.Movements) != 2 || len(second.Movements) != 1 {
		t.Fatalf("movements = %d then %d, want 2 then 1",
			len(first.Movements), len(second.Movements))
	}
}

// TestAResumedWalkIsBoundedByTheCursor.
//
// "until" is what stops a resumed run at already-synced history instead of
// re-walking to the address's first transaction. Passing the high-water mark as
// "before" instead would walk backwards from it — re-reading old history and
// never seeing anything new, which looks exactly like a wallet with no activity.
func TestAResumedWalkIsBoundedByTheCursor(t *testing.T) {
	client := &stubRPC{}
	source := newTestSource(t, client, Config{PageSize: 5})
	known := signature(0x51).String()

	result, err := source.FetchWindow(context.Background(), testJob(source),
		walletsync.Cursor{LastTxID: &known})
	if err != nil {
		t.Fatalf("FetchWindow: %v", err)
	}
	if !result.Done {
		t.Fatal("an empty page did not report the stream caught up")
	}
	if len(client.listOpts) != 1 {
		t.Fatalf("list calls = %d, want 1", len(client.listOpts))
	}
	if client.listOpts[0].Until != signature(0x51) {
		t.Fatalf("until = %s, want the cursor %s", client.listOpts[0].Until, signature(0x51))
	}
	if !client.listOpts[0].Before.IsZero() {
		t.Fatalf("before = %s, want unset: a resumed run starts at the newest signature",
			client.listOpts[0].Before)
	}
	// Nothing was accepted, so the high-water mark must not move.
	if result.Next.LastTxID == nil || *result.Next.LastTxID != known {
		t.Fatalf("cursor = %v, want it left at %s", result.Next.LastTxID, known)
	}
}

// TestAnUnfinalizedSignatureIsNeitherRecordedNorConsumed.
//
// History sync writes are not conditional on a re-check, so a merely-confirmed
// transaction that is later dropped would leave a credit with no chain behind
// it. Skipping it is only half the job: letting it become the high-water mark
// would drop it permanently once it finalized.
func TestAnUnfinalizedSignatureIsNeitherRecordedNorConsumed(t *testing.T) {
	pending := &solanarpc.TransactionSignature{
		Signature:          signature(0x61),
		ConfirmationStatus: solanarpc.ConfirmationStatusConfirmed,
	}
	settled := finalized(0x62)
	client := &stubRPC{
		pages: [][]*solanarpc.TransactionSignature{{pending, settled}},
		results: map[solanago.Signature]*solanarpc.GetTransactionResult{
			signature(0x61): buildResult(t, txSpec{
				staticKeys: []solanago.PublicKey{key(7)},
				pre:        []uint64{0}, post: []uint64{9_000_000_000},
			}),
			signature(0x62): buildResult(t, txSpec{
				staticKeys: []solanago.PublicKey{key(7)},
				pre:        []uint64{0}, post: []uint64{1_000_000_000},
			}),
		},
	}
	source := newTestSource(t, client, Config{PageSize: 5})

	result, err := source.FetchWindow(context.Background(), testJob(source), walletsync.Cursor{})
	if err != nil {
		t.Fatalf("FetchWindow: %v", err)
	}
	if len(result.Movements) != 1 || result.Movements[0].Amount.String() != "1" {
		t.Fatalf("movements = %+v, want only the finalized 1 SOL", result.Movements)
	}
	if result.Next.LastTxID == nil || *result.Next.LastTxID != settled.Signature.String() {
		t.Fatalf("cursor = %v, want the finalized signature %s — the pending one must be walked again",
			result.Next.LastTxID, settled.Signature)
	}
}

// TestAZeroDeltaIsNotALedgerRow. A transaction is indexed under every account it
// names, and most of them are read-only references that moved nothing.
func TestAZeroDeltaIsNotALedgerRow(t *testing.T) {
	if _, ok := oneMovement(t, txSpec{
		staticKeys: []solanago.PublicKey{key(9), key(7)},
		pre:        []uint64{10_000_000_000, 4_000},
		post:       []uint64{9_999_995_000, 4_000},
		fee:        5_000,
	}, walletsync.StreamJob{}); ok {
		t.Fatal("an untouched account produced a ledger movement")
	}
}

// TestBalanceArraysThatDoNotSpanTheAccountKeysAreRefused. A short array means
// the node and this source disagree about the index space; reading a prefix of
// it would attribute money to whatever address happened to be at that index.
func TestBalanceArraysThatDoNotSpanTheAccountKeysAreRefused(t *testing.T) {
	client := &stubRPC{
		pages: [][]*solanarpc.TransactionSignature{{finalized(0x31)}},
		results: map[solanago.Signature]*solanarpc.GetTransactionResult{
			signature(0x31): buildResult(t, txSpec{
				staticKeys: []solanago.PublicKey{key(9), key(7)},
				pre:        []uint64{10_000_000_000},
				post:       []uint64{9_000_000_000},
			}),
		},
	}
	source := newTestSource(t, client, Config{PageSize: 5})
	if _, err := source.FetchWindow(
		context.Background(), testJob(source), walletsync.Cursor{},
	); err == nil {
		t.Fatal("mismatched balance arrays were decoded anyway")
	}
}

// TestAFetchFailureIsNotAnEmptyWindow. Returning no movements on error looks
// identical to "this address has no history", and the engine would mark the
// stream caught up.
func TestAFetchFailureIsNotAnEmptyWindow(t *testing.T) {
	source := newTestSource(t, &stubRPC{listErr: errors.New("node unavailable")}, Config{})
	if _, err := source.FetchWindow(
		context.Background(), testJob(source), walletsync.Cursor{},
	); err == nil {
		t.Fatal("a failed fetch was reported as a successful empty window")
	}

	getFailed := &stubRPC{
		pages:  [][]*solanarpc.TransactionSignature{{finalized(0x31)}},
		getErr: errors.New("transaction unavailable"),
	}
	source = newTestSource(t, getFailed, Config{})
	if _, err := source.FetchWindow(
		context.Background(), testJob(source), walletsync.Cursor{},
	); err == nil {
		t.Fatal("an unreadable transaction was reported as no movement")
	}
}

// TestAnUnfinalizedSignatureCapsTheHighWaterBelowItself.
//
// Skipping an unfinalized signature is only safe if NOTHING NEWER is promoted
// past it: the cursor is a high-water mark and the next run's "until" returns
// only what is strictly newer, so a high-water above a skipped signature means
// that signature is never offered again. Here the skipped entry sits between two
// finalized ones — which a node honouring Commitment never produces, and a node
// that ignores it can. The cost of being wrong is one row of real money lost
// permanently with no error, so the drain drops its candidate instead of
// trusting the ordering.
func TestAnUnfinalizedSignatureCapsTheHighWaterBelowItself(t *testing.T) {
	credit := txSpec{
		staticKeys: []solanago.PublicKey{key(9), key(7)},
		pre:        []uint64{10_000_000_000, 0},
		post:       []uint64{8_999_995_000, 1_000_000_000},
		fee:        5_000,
	}
	results := map[solanago.Signature]*solanarpc.GetTransactionResult{}
	for _, seed := range []byte{0x71, 0x72, 0x73} {
		results[signature(seed)] = buildResult(t, credit)
	}
	newer, older := finalized(0x71), finalized(0x73)
	stale := &solanarpc.TransactionSignature{
		Signature:          signature(0x72),
		ConfirmationStatus: solanarpc.ConfirmationStatusConfirmed,
	}
	client := &stubRPC{
		pages:   [][]*solanarpc.TransactionSignature{{newer, stale, older}},
		results: results,
	}
	source := newTestSource(t, client, Config{PageSize: 5})

	result, err := source.FetchWindow(context.Background(), testJob(source), walletsync.Cursor{})
	if err != nil {
		t.Fatalf("FetchWindow: %v", err)
	}
	if !result.Done {
		t.Fatal("a short page did not report the stream caught up")
	}
	if len(result.Movements) != 2 {
		t.Fatalf("movements = %d, want the 2 finalized ones", len(result.Movements))
	}
	if result.Next.LastTxID == nil {
		t.Fatal("the high-water was not set at all")
	}
	if *result.Next.LastTxID == newer.Signature.String() {
		t.Fatalf("high-water = %s, above the skipped %s: the next run's until would never return it again",
			*result.Next.LastTxID, stale.Signature)
	}
	if *result.Next.LastTxID != older.Signature.String() {
		t.Fatalf("high-water = %s, want the newest signature BELOW the skipped one (%s)",
			*result.Next.LastTxID, older.Signature)
	}
}

// TestTheNodeIsAskedForFinalizedVersionedTransactions pins the two RPC options
// that no arithmetic test can see, because a stub answers whatever it is asked.
//
// Dropping MaxSupportedTransactionVersion makes a real node REFUSE every
// address-lookup-table transaction — the majority of Solana traffic — and the
// lane errors on almost every wallet instead of syncing it. Dropping the
// finalized commitment lets merely-confirmed money into a ledger whose writes
// are never re-checked. Both are one deleted line and both were invisible here.
func TestTheNodeIsAskedForFinalizedVersionedTransactions(t *testing.T) {
	client := &stubRPC{
		pages: [][]*solanarpc.TransactionSignature{{finalized(0x31)}},
		results: map[solanago.Signature]*solanarpc.GetTransactionResult{
			signature(0x31): buildResult(t, txSpec{
				staticKeys: []solanago.PublicKey{key(9), key(7)},
				pre:        []uint64{10_000_000_000, 0},
				post:       []uint64{8_999_995_000, 1_000_000_000},
				fee:        5_000,
			}),
		},
	}
	source := newTestSource(t, client, Config{PageSize: 5})
	if _, err := source.FetchWindow(
		context.Background(), testJob(source), walletsync.Cursor{},
	); err != nil {
		t.Fatalf("FetchWindow: %v", err)
	}

	if len(client.listOpts) != 1 {
		t.Fatalf("list calls = %d, want 1", len(client.listOpts))
	}
	if got := client.listOpts[0].Commitment; got != solanarpc.CommitmentFinalized {
		t.Fatalf("signature listing commitment = %q, want finalized: unconfirmed history is unrecoverable once written", got)
	}
	if len(client.getOpts) != 1 {
		t.Fatalf("getTransaction calls = %d, want 1", len(client.getOpts))
	}
	opts := client.getOpts[0]
	if opts.Commitment != solanarpc.CommitmentFinalized {
		t.Fatalf("getTransaction commitment = %q, want finalized", opts.Commitment)
	}
	if opts.MaxSupportedTransactionVersion == nil {
		t.Fatal("MaxSupportedTransactionVersion is unset: a real node refuses every v0 transaction")
	}
	if *opts.MaxSupportedTransactionVersion != 0 {
		t.Fatalf("MaxSupportedTransactionVersion = %d, want 0 (versioned transactions admitted)",
			*opts.MaxSupportedTransactionVersion)
	}
	// Base64, because the balance arrays are indexed by the STATIC keys plus
	// meta.LoadedAddresses. jsonParsed encoding folds the loaded addresses into
	// message.accountKeys itself, so the same assembly would count them twice.
	if opts.Encoding != solanago.EncodingBase64 {
		t.Fatalf("encoding = %q, want base64", opts.Encoding)
	}
}

// TestAForeignStreamIsRefused keeps a misrouted job from being served with
// Solana semantics.
func TestAForeignStreamIsRefused(t *testing.T) {
	source := newTestSource(t, &stubRPC{}, Config{})
	job := testJob(source)
	job.Stream = walletsync.StreamEVMTokenTx
	if _, err := source.FetchWindow(
		context.Background(), job, walletsync.Cursor{},
	); err == nil {
		t.Fatal("an EVM token stream was served by the Solana source")
	}
}
