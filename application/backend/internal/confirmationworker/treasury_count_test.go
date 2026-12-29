package confirmationworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/routes/publicapi"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// The console's row for the person, as its door writes it before calling the Count.
func (f *treasuryFixture) consoleAudit(t *testing.T, asset uuid.UUID, position int64, gap string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, after_state, occurred_at)
		VALUES (?, 'admin_user', 'owner@example.test', 'admin_console.treasury.count', 'chain_asset', ?,
		        jsonb_build_object('network_id', ?::text, 'position', ?::bigint, 'expected_gap', ?::text,
		                           'reason', 'topped up from the exchange'),
		        clock_timestamp())`, id, asset.String(), f.blockchainID.String(), position, gap)
	return id
}

// A reader's reading of the treasury, on the scanner's own block at position.
func (f *treasuryFixture) readTreasury(t *testing.T, asset uuid.UUID, position int64, balance string) {
	t.Helper()
	f.block(t, position)
	if err := treasurycustody.Record(t.Context(), f.db, treasurycustody.Reading{
		BlockchainID: f.blockchainID, ChainAssetID: asset, Position: position,
		BlockHash: f.blockHash(position), Source: treasurycustody.SourceNode, TreasuryBalance: balance,
	}); err != nil {
		t.Fatalf("record the treasury reading: %v", err)
	}
}

func (f *treasuryFixture) countRequest(t *testing.T, asset uuid.UUID, position int64, gap string) ops.CountRequest {
	t.Helper()
	return ops.CountRequest{
		ChainAssetID: asset, Position: position, ExpectedGap: gap,
		Reason: "topped up from the exchange", ConsoleAuditEventID: f.consoleAudit(t, asset, position, gap),
		Operator: "operator:test",
	}
}

func (f *treasuryFixture) countTreasury(
	t *testing.T, asset uuid.UUID, position int64, gap string,
) (ops.TreasuryCount, error) {
	t.Helper()
	return ops.CountTreasury(t.Context(), f.db, f.countRequest(t, asset, position, gap), PostingPaths())
}

func requireCountRefusal(t *testing.T, err error, code, rule string) {
	t.Helper()
	var refusal *ops.CountRefusal
	if !errors.As(err, &refusal) {
		t.Fatalf("count error = %v, want refusal %s/%s", err, code, rule)
	}
	if refusal.Code != code || refusal.Rule != rule {
		t.Fatalf("count refused %s/%s (%s), want %s/%s", refusal.Code, refusal.Rule, refusal.Message, code, rule)
	}
}

type storedEvaluation struct {
	Evaluated bool    `gorm:"column:evaluated"`
	Reason    *string `gorm:"column:unsettled_reason"`
	Counted   *string `gorm:"column:treasury_counted"`
}

// What the idle tail stored for the asset's reading.
func (f *treasuryFixture) evaluation(t *testing.T, asset uuid.UUID) storedEvaluation {
	t.Helper()
	var stored storedEvaluation
	if err := f.db.Raw(`
		SELECT evaluated_at IS NOT NULL AS evaluated, unsettled_reason, trim_scale(treasury_counted)::text AS treasury_counted
		  FROM treasury_custody WHERE blockchain_id = ? AND chain_asset_id = ?`, f.blockchainID, asset).
		Scan(&stored).Error; err != nil {
		t.Fatalf("read the evaluation: %v", err)
	}
	return stored
}

func (f *treasuryFixture) adjustments(t *testing.T, asset uuid.UUID) []string {
	t.Helper()
	var rows []string
	if err := f.db.Raw(`
		SELECT posting.direction || ' ' || trim_scale(posting.amount)::text || ' at ' || count.position
		  FROM ledger_postings AS posting
		  JOIN treasury_counts AS count ON count.posting_id = posting.id
		 WHERE posting.chain_asset_id = ? AND posting.source_type = 'operator_adjustment'
		 ORDER BY count.position`, asset).Scan(&rows).Error; err != nil {
		t.Fatalf("read the adjustments: %v", err)
	}
	return rows
}

// A Count credits the gap once; the branch never posts what it covered (without the pin the ledger reads 200),
// only what lies above it.
func TestACountCreditsTheGapOnceAndPinsIt(t *testing.T) {
	t.Parallel()
	f := seedTreasuryNetwork(t, tronTreasury)
	before, _ := f.record(t, treasuryTransaction{position: 10, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "100"},
	}})
	f.readTreasury(t, f.assetID, 50, "100")
	f.requireIdle(t)
	if got := f.evaluation(t, f.assetID); !got.Evaluated || got.Reason != nil || got.Counted == nil || *got.Counted != "0" {
		t.Fatalf("evaluation = %+v, want settled with nothing counted", got)
	}

	// One reorg before the Count took the block at 20, one after it the counted block, and neither one below them.
	replaced := func(position int64) {
		mustExec(t, f.db, `
			INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
			VALUES (gen_random_uuid(), ?, ?, 'taken by a reorg', ?, now(), 'orphaned')`,
			f.blockchainID, position, f.blockHash(position-1))
	}
	replaced(20)
	// Still unconfirmed when the Count comes.
	spend, _ := f.record(t, treasuryTransaction{position: 55, pending: true, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "-1"},
	}})
	count, err := f.countTreasury(t, f.assetID, 50, "100")
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if count.TreasuryCustody != "100" || count.Counted != "0" || count.Gap != "100" || count.Position != 50 ||
		count.CreatedBy != "owner@example.test" {
		t.Fatalf("count = %+v, want 100 counted at 50 by the console's person", count)
	}
	if position, opened := f.gate(t, f.assetID); !opened || position != 50 {
		t.Fatalf("gate = %d/%t, want the first Count to open it at 50", position, opened)
	}

	replaced(50)
	// What a walk stores below the pin after the Count was in the balance it read.
	walked, _ := f.record(t, treasuryTransaction{position: 20, pending: true, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "3"},
	}})
	f.drain(t)
	f.requireIdle(t)
	if got := append(f.posted(t, before), f.posted(t, walked)...); len(got) != 0 {
		t.Fatalf("the branch posted %q below the pin", got)
	}
	if incidents := f.incidents(t); len(incidents) != 1 || incidents[0].TransactionID != spend {
		t.Fatalf("incidents = %+v, want the spend above the pin named", incidents)
	}
	if got := f.balance(t, f.assetID); !got.Equal(decimal.NewFromInt(99)) {
		t.Fatalf("balance = %s, want the 100 counted once, less the 1 spent", got)
	}

	after, _ := f.record(t, treasuryTransaction{position: 60, pending: true, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "7"},
	}})
	f.drain(t)
	if got := f.posted(t, after); len(got) != 1 {
		t.Fatalf("postings above the pin = %q, want the branch to post the 7", got)
	}
	if got := f.balance(t, f.assetID); !got.Equal(decimal.NewFromInt(106)) {
		t.Fatalf("balance = %s, want 100 - 1 + 7", got)
	}
	f.readTreasury(t, f.assetID, 70, "106")
	f.requireIdle(t)
	if got := f.evaluation(t, f.assetID); got.Reason != nil || got.Counted == nil || *got.Counted != "106" {
		t.Fatalf("evaluation = %+v, want the counted 100, the posted 1 and 7 at 70", got)
	}
	_, err = f.countTreasury(t, f.assetID, 70, "1")
	requireCountRefusal(t, err, ops.CountNothingToCount, "")
}

func TestTheCountRefusesWhatItCannotCount(t *testing.T) {
	t.Parallel()
	t.Run("no reading", func(t *testing.T) {
		f := seedTreasuryNetwork(t, tronTreasury)
		_, err := f.countTreasury(t, f.assetID, 50, "1")
		requireCountRefusal(t, err, ops.CountNotSettled, "not_read")
	})
	t.Run("a reading that moved", func(t *testing.T) {
		f := seedTreasuryNetwork(t, tronTreasury)
		f.readTreasury(t, f.assetID, 50, "5")
		f.readTreasury(t, f.assetID, 51, "5")
		_, err := f.countTreasury(t, f.assetID, 50, "5")
		requireCountRefusal(t, err, ops.CountReadingMoved, "")
	})
	t.Run("a gap that changed", func(t *testing.T) {
		f := seedTreasuryNetwork(t, tronTreasury)
		f.readTreasury(t, f.assetID, 50, "5")
		_, err := f.countTreasury(t, f.assetID, 50, "4")
		requireCountRefusal(t, err, ops.CountStale, "")
	})
	t.Run("a reading already counted", func(t *testing.T) {
		f := seedTreasuryNetwork(t, legacyTreasury)
		f.readTreasury(t, f.assetID, 50, "5")
		if _, err := f.countTreasury(t, f.assetID, 50, "5"); err != nil {
			t.Fatalf("first count: %v", err)
		}
		_, err := f.countTreasury(t, f.assetID, 50, "5")
		requireCountRefusal(t, err, ops.CountStale, "")
		token := f.token(t, "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t", 1)
		f.readTreasury(t, token, 50, "3")
		if _, err := f.countTreasury(t, token, 50, "3"); err != nil {
			t.Fatalf("the network's other asset at the position of a count: %v", err)
		}
	})
	t.Run("nothing to count", func(t *testing.T) {
		f := seedTreasuryNetwork(t, tronTreasury)
		f.readTreasury(t, f.assetID, 50, "0")
		_, err := f.countTreasury(t, f.assetID, 50, "1")
		requireCountRefusal(t, err, ops.CountNothingToCount, "")
	})
	// The ledger above the chain is an alarm: no button, and no count.
	t.Run("a negative gap", func(t *testing.T) {
		f := seedTreasuryNetwork(t, tronTreasury)
		credit, _ := f.record(t, treasuryTransaction{position: 10, effects: []treasuryEffect{
			{address: f.network.treasury, amount: "10"},
		}})
		f.postAsOurs(t, credit)
		f.readTreasury(t, f.assetID, 50, "9")
		_, err := f.countTreasury(t, f.assetID, 50, "1")
		requireCountRefusal(t, err, ops.CountNegativeGap, "")
		if got := f.balance(t, f.assetID); !got.Equal(decimal.NewFromInt(10)) {
			t.Fatalf("balance = %s, want the refused count to change nothing", got)
		}
	})
	t.Run("beyond the scanner", func(t *testing.T) {
		f := seedTreasuryNetwork(t, tronTreasury)
		f.readTreasury(t, f.assetID, treasuryProcessedPosition+1, "5")
		_, err := f.countTreasury(t, f.assetID, treasuryProcessedPosition+1, "5")
		requireCountRefusal(t, err, ops.CountNotSettled, treasurycustody.ReasonNotCovered)
	})
	t.Run("a reading of a block the scanner replaced", func(t *testing.T) {
		f := seedTreasuryNetwork(t, tronTreasury)
		f.block(t, 50)
		if err := treasurycustody.Record(t.Context(), f.db, treasurycustody.Reading{
			BlockchainID: f.blockchainID, ChainAssetID: f.assetID, Position: 50, BlockHash: "a-fork's-block",
			Source: treasurycustody.SourceNode, TreasuryBalance: "5",
		}); err != nil {
			t.Fatal(err)
		}
		_, err := f.countTreasury(t, f.assetID, 50, "5")
		requireCountRefusal(t, err, ops.CountNotSettled, treasurycustody.ReasonReadingOrphaned)
	})
	t.Run("a treasury movement still unconfirmed", func(t *testing.T) {
		f := seedTreasuryNetwork(t, tronTreasury)
		f.record(t, treasuryTransaction{position: 40, stalled: true, effects: []treasuryEffect{
			{address: f.network.treasury, amount: "5"},
		}})
		f.readTreasury(t, f.assetID, 50, "5")
		_, err := f.countTreasury(t, f.assetID, 50, "5")
		requireCountRefusal(t, err, ops.CountNotSettled, treasurycustody.ReasonMovementUnconfirmed)
	})
	t.Run("an outside movement the branch has yet to post", func(t *testing.T) {
		f := seedTreasuryNetwork(t, tronTreasury)
		mustExec(t, f.db, `INSERT INTO treasury_funding_gates (blockchain_id, chain_asset_id, opened_position)
			VALUES (?, ?, 20)`, f.blockchainID, f.assetID)
		f.record(t, treasuryTransaction{position: 40, effects: []treasuryEffect{
			{address: f.network.treasury, amount: "5"},
		}})
		// A payment to another still confirming is not this movement's.
		f.record(t, treasuryTransaction{position: 900, pending: true, effects: []treasuryEffect{
			{address: f.network.foreign, amount: "1"},
		}})
		f.readTreasury(t, f.assetID, 50, "5")
		_, err := f.countTreasury(t, f.assetID, 50, "5")
		requireCountRefusal(t, err, ops.CountNotSettled, treasurycustody.ReasonMovementUnposted)
		f.drain(t)
		_, err = f.countTreasury(t, f.assetID, 50, "5")
		requireCountRefusal(t, err, ops.CountNothingToCount, "")
	})
	t.Run("an asset no treasury holds", func(t *testing.T) {
		f := seedTreasuryNetwork(t, tronTreasury)
		_, err := f.countTreasury(t, uuid.New(), 50, "5")
		if !errors.Is(err, ops.ErrCountAssetNotFound) {
			t.Fatalf("count error = %v, want not found", err)
		}
	})
	t.Run("a console audit row that is not an operator's, or is spent", func(t *testing.T) {
		f := seedTreasuryNetwork(t, legacyTreasury)
		f.readTreasury(t, f.assetID, 50, "5")
		request := f.countRequest(t, f.assetID, 50, "5")
		worker := uuid.New()
		mustExec(t, f.db, `
			INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, occurred_at)
			VALUES (?, 'worker', 'confirmation', 'admin_console.treasury.count', 'chain_asset', 'x', clock_timestamp())`,
			worker)
		spoofed := request
		spoofed.ConsoleAuditEventID = worker
		if _, err := ops.CountTreasury(t.Context(), f.db, spoofed, PostingPaths()); !errors.Is(err, ops.ErrInvalidCount) {
			t.Fatalf("count backed by a worker's row = %v, want invalid", err)
		}
		if _, err := ops.CountTreasury(t.Context(), f.db, request, PostingPaths()); err != nil {
			t.Fatalf("count: %v", err)
		}
		// The same request again: past its row it would meet count_stale.
		if _, err := ops.CountTreasury(t.Context(), f.db, request, PostingPaths()); !errors.Is(err, ops.ErrInvalidCount) {
			t.Fatalf("count backed by a spent row = %v, want invalid", err)
		}
	})
	t.Run("zero on an asset that is not waiting for its first Count", func(t *testing.T) {
		f := seedTreasuryNetwork(t, tronTreasury)
		f.readTreasury(t, f.assetID, 50, "0")
		_, err := f.countTreasury(t, f.assetID, 50, "0")
		requireCountRefusal(t, err, ops.CountNothingToCount, "")
	})
	t.Run("zero where there is a gap", func(t *testing.T) {
		f := seedTreasuryNetwork(t, evmTreasury)
		f.readTreasury(t, f.assetID, 50, "1")
		_, err := f.countTreasury(t, f.assetID, 50, "0")
		requireCountRefusal(t, err, ops.CountStale, "")
	})
}

// The checker's P2: a key holder cannot put a Count on a console user through another row of theirs. The row must be
// the console's record of this very Count, a few minutes old at most.
func TestTheCountIsBoundToItsConsoleAuditRow(t *testing.T) {
	t.Parallel()
	f := seedTreasuryNetwork(t, legacyTreasury)
	f.readTreasury(t, f.assetID, 50, "5")
	type row struct {
		action, target, network string
		position                int64
		gap, reason, age        string
	}
	write := func(r row) uuid.UUID {
		t.Helper()
		id := uuid.New()
		mustExec(t, f.db, `
			INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, after_state, occurred_at)
			VALUES (?, 'admin_user', 'another@example.test', ?, 'chain_asset', ?,
			        jsonb_build_object('network_id', ?::text, 'position', ?::bigint, 'expected_gap', ?::text,
			                           'reason', ?::text),
			        clock_timestamp() - ?::interval)`, id, r.action, r.target, r.network, r.position, r.gap, r.reason, r.age)
		return id
	}
	count := func(audit uuid.UUID) (ops.TreasuryCount, error) {
		return ops.CountTreasury(t.Context(), f.db, ops.CountRequest{
			ChainAssetID: f.assetID, Position: 50, ExpectedGap: "5",
			Reason: "topped up", ConsoleAuditEventID: audit, Operator: "operator:test",
		}, PostingPaths())
	}
	this := row{"admin_console.treasury.count", f.assetID.String(), f.blockchainID.String(), 50, "5", "topped up", "0 seconds"}
	monthOld := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, occurred_at)
		VALUES (?, 'admin_user', 'another@example.test', 'admin_console.sweeps.run', 'blockchain', ?,
		        clock_timestamp() - interval '30 days')`, monthOld, f.blockchainID.String())
	const notACount, another, stale = "is not a console operator's count", "records another decision", "not from the last few minutes"
	for _, test := range []struct {
		name, refusal string
		audit         uuid.UUID
	}{
		{"a month-old sweep run", notACount, monthOld},
		{"another console action", notACount,
			write(row{"admin_console.sweeps.run", this.target, this.network, 50, "5", this.reason, this.age})},
		{"another asset", another, write(row{this.action, uuid.NewString(), this.network, 50, "5", this.reason, this.age})},
		{"another network", another, write(row{this.action, this.target, uuid.NewString(), 50, "5", this.reason, this.age})},
		{"another position", another, write(row{this.action, this.target, this.network, 49, "5", this.reason, this.age})},
		{"another gap", another, write(row{this.action, this.target, this.network, 50, "4", this.reason, this.age})},
		{"another reason", another,
			write(row{this.action, this.target, this.network, 50, "5", "topped up from the faucet", this.age})},
		{"the reason in another case", another, write(row{this.action, this.target, this.network, 50, "5", "Topped up", this.age})},
		{"older than a few minutes", stale,
			write(row{this.action, this.target, this.network, 50, "5", this.reason, "10 minutes"})},
		{"stamped ahead of the database clock", stale,
			write(row{this.action, this.target, this.network, 50, "5", this.reason, "-10 minutes"})},
	} {
		if _, err := count(test.audit); !errors.Is(err, ops.ErrInvalidCount) || !strings.Contains(err.Error(), test.refusal) {
			t.Errorf("a count backed by %s = %v, want invalid: %s", test.name, err, test.refusal)
		}
	}
	if got := f.adjustments(t, f.assetID); len(got) != 0 {
		t.Fatalf("adjustments = %q, want none from a row that is not this Count's", got)
	}
	counted, err := count(write(this))
	if err != nil {
		t.Fatalf("count backed by its own row: %v", err)
	}
	if counted.CreatedBy != "another@example.test" {
		t.Fatalf("created_by = %q, want the person the row names", counted.CreatedBy)
	}
}

// The checker's P4: an EVM treasury the ledger already counts in full has no gap to credit, so its first Count is
// a start: no adjustment and no audit event of its own, only the pin and the gate. Outside spends then post.
func TestAZeroGapStartsEVMCounting(t *testing.T) {
	t.Parallel()
	f := seedTreasuryNetwork(t, evmTreasury)
	swept, _ := f.record(t, treasuryTransaction{position: 10, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "1"},
	}})
	f.postAsOurs(t, swept)
	f.readTreasury(t, f.assetID, 50, "1")
	f.requireIdle(t)
	f.requireReason(t, f.assetID, "needs_count")
	if body := string(getTreasury(t, publicapi.NewTreasuryHandler(f.db, nil, PostingPaths()))); !strings.Contains(
		body, `"gap_state":"none"`) {
		t.Fatalf("overview = %s, want no gap", body)
	}

	request := fmt.Sprintf(`{"asset_id":%q,"position":50,"expected_gap":"0",`+
		`"reason":"topped up from the exchange","console_audit_event_id":%q}`,
		f.assetID, f.consoleAudit(t, f.assetID, 50, "0"))
	var response *httptest.ResponseRecorder
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		response = postCount(t, publicapi.NewTreasuryHandler(runtime, nil, PostingPaths()), request)
	})
	if response.Code != http.StatusCreated {
		t.Fatalf("status %d %s, want 201", response.Code, response.Body.String())
	}
	requireTheSpec(t, "/admin/treasury/counts", "post", "201", response.Body.Bytes())
	var started map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &started); err != nil {
		t.Fatal(err)
	}
	if started["gap"] != "0" || started["counted"] != "1" || started["posting_id"] != nil || started["audit_event_id"] != nil {
		t.Fatalf("start = %s, want a gap of 0 with no adjustment and no audit event", response.Body.String())
	}
	if position, opened := f.gate(t, f.assetID); !opened || position != 50 {
		t.Fatalf("gate = %d/%t, want the start to open it at 50", position, opened)
	}
	if status := f.status(t, f.assetID); !status.Counted || status.Reason != nil {
		t.Fatalf("status = %+v, want counted since the start", status)
	}
	if got := f.balance(t, f.assetID); !got.Equal(decimal.NewFromInt(1)) {
		t.Fatalf("balance = %s, want the swept 1 alone", got)
	}
	payouts := publicapi.NewTreasuryHandler(f.db, map[uuid.UUID]treasurycustody.PayoutCeiling{f.blockchainID: {
		Fee: bigInt(1_000_000_000_000_000), TokenFee: bigInt(1_000_000_000_000_000),
		LedgerFee: bigInt(1_000_000_000_000_000),
	}}, PostingPaths())
	if got := overviewAsset(t, payouts, f.assetID).Payable; got != "0.999" {
		t.Fatalf("payable = %s, want the 1 read less the 0.001 fee ceiling", got)
	}

	spend, _ := f.record(t, treasuryTransaction{position: 60, pending: true, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "-0.4"},
		{address: f.network.treasury, amount: "-0.000021", fee: true},
	}})
	f.drain(t)
	if got := f.posted(t, spend); len(got) != 2 {
		t.Fatalf("postings of the outside spend = %q, want its debit and its fee", got)
	}
	if incidents := f.incidents(t); len(incidents) != 1 || incidents[0].TransactionID != spend {
		t.Fatalf("incidents = %+v, want the outside spend raised", incidents)
	}
	if got := f.balance(t, f.assetID); !got.Equal(decimal.RequireFromString("0.599979")) {
		t.Fatalf("balance = %s, want 1 less the 0.400021 spent", got)
	}
	if got := overviewAsset(t, payouts, f.assetID).Payable; got != "0.598979" {
		t.Fatalf("payable = %s, want the 1 read less the 0.400021 spent above it and the fee ceiling", got)
	}
}

// The checker's P1 and P1b: the pin leaves the treasury's side to the Count, not the debit of our other address.
// Hidden below the pin, that debit never posts, and the ledger counts the money it moved twice.
func TestThePinLeavesOurOtherAddressesDebitToTheBranch(t *testing.T) {
	t.Parallel()
	t.Run("EVM before its first Count", func(t *testing.T) {
		f := seedTreasuryNetwork(t, evmChecksummedTreasury)
		// As the effects spell its wallets.
		f.network.treasury, f.network.ours = lowerASCII(f.network.treasury), lowerASCII(f.network.ours)
		f.track(t, 10, "2")
		recovery, _ := f.record(t, treasuryTransaction{position: 30, effects: []treasuryEffect{
			{address: f.network.ours, amount: "-2"}, {address: f.network.treasury, amount: "2"},
		}})
		f.drain(t)
		f.readTreasury(t, f.assetID, 50, "2")
		if _, err := f.countTreasury(t, f.assetID, 50, "2"); err != nil {
			t.Fatalf("count: %v", err)
		}
		f.drain(t)
		if got, want := f.posted(t, recovery), []string{f.network.ours + " debit 2"}; !slices.Equal(got, want) {
			t.Fatalf("postings of the move = %q, want our address's debit alone %q", got, want)
		}
		if got, held := f.balance(t, f.assetID), f.custody(t, f.assetID); !got.Equal(held) || !held.Equal(decimal.NewFromInt(2)) {
			t.Fatalf("the ledger reads %s against %s held, want exactly the 2 held", got, held)
		}
	})
	t.Run("Tron, its tracking posted late and a Count before the late claim", func(t *testing.T) {
		f := seedTreasuryNetwork(t, tronTreasury)
		f.completeHistory(t, 1, f.assetID)
		f.drain(t)
		recovery, _ := f.record(t, treasuryTransaction{position: 20, pending: true, effects: []treasuryEffect{
			{address: f.network.ours, amount: "-4.99"}, {address: f.network.treasury, amount: "4.99"},
			{address: f.network.ours, amount: "-0.01", fee: true},
		}})
		f.drain(t)
		// The money it moved, posted only now, as a late sweep link posts it.
		f.track(t, 10, "5")
		// The reading also finds 6 that no history showed.
		f.readTreasury(t, f.assetID, 50, "10.99")
		if _, err := f.countTreasury(t, f.assetID, 50, "6"); err != nil {
			t.Fatalf("count: %v", err)
		}
		f.drain(t)
		if got, want := f.posted(t, recovery), []string{
			f.network.ours + " debit 4.99", f.network.treasury + " credit 4.99", f.network.ours + " debit 0.01",
		}; !slices.Equal(got, want) {
			t.Fatalf("postings of the move = %q, want both sides %q", got, want)
		}
		// The treasury's 10.99, and nothing left at our address.
		if got := f.balance(t, f.assetID); !got.Equal(decimal.RequireFromString("10.99")) {
			t.Fatalf("the ledger reads %s, want the 10.99 on chain", got)
		}
	})
}

// On a gate the catch-up opened, a Count credits what no history showed and moves only the pin.
func TestACountBelowAnOpenGateOnlyMovesThePin(t *testing.T) {
	t.Parallel()
	f := seedTreasuryNetwork(t, tronTreasury)
	token := f.token(t, "tron:trc20:TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t", 1)
	had, _ := f.record(t, treasuryTransaction{position: 10, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "100"},
	}})
	f.completeHistory(t, 1, f.assetID, token)
	f.drain(t)
	if position, opened := f.gate(t, f.assetID); !opened || position != 10 {
		t.Fatalf("gate = %d/%t, want the catch-up to open it at 10", position, opened)
	}
	// Money no history showed, found by the reading: the Count credits it and the gate stays where it was.
	f.readTreasury(t, f.assetID, 50, "130")
	if _, err := f.countTreasury(t, f.assetID, 50, "30"); err != nil {
		t.Fatalf("count: %v", err)
	}
	if position, _ := f.gate(t, f.assetID); position != 10 {
		t.Fatalf("gate moved to %d; only the pin moves", position)
	}
	// Stored after the Count: a movement of its own block, which it took in, and one of an asset it never read.
	f.record(t, treasuryTransaction{position: 50, pending: true, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "5"},
	}})
	f.record(t, treasuryTransaction{position: 45, pending: true, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "4", asset: token},
	}})
	f.drain(t)
	if got := f.balance(t, f.assetID); !got.Equal(decimal.NewFromInt(130)) {
		t.Fatalf("balance = %s, want 130", got)
	}
	projectCanonicalOrphan(t, f.db, had, "treasury-pin-test")
	f.reinclude(t, had, 11)
	f.drain(t)
	if got := f.balance(t, f.assetID); !got.Equal(decimal.NewFromInt(130)) {
		t.Fatalf("balance = %s once a reorg moved the 100 the ledger had before the Count, want 130", got)
	}
	if got := f.balance(t, token); !got.Equal(decimal.NewFromInt(4)) {
		t.Fatalf("the token nobody counted reads %s, want its 4", got)
	}
}

// A legacy Bitcoin treasury has no branch: each outside top-up is a new gap, counted again; no gate opens.
func TestAFamilyWithoutTheBranchCountsEachTopUp(t *testing.T) {
	t.Parallel()
	f := seedTreasuryNetwork(t, legacyTreasury)
	f.readTreasury(t, f.assetID, 50, "0.001")
	if _, err := f.countTreasury(t, f.assetID, 50, "0.001"); err != nil {
		t.Fatalf("first count: %v", err)
	}
	if _, opened := f.gate(t, f.assetID); opened {
		t.Fatal("a family without the branch opened a gate")
	}
	f.record(t, treasuryTransaction{position: 60, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "0.0005"},
	}})
	f.drain(t)
	f.readTreasury(t, f.assetID, 70, "0.0015")
	if _, err := f.countTreasury(t, f.assetID, 70, "0.0005"); err != nil {
		t.Fatalf("second count: %v", err)
	}
	if got := f.adjustments(t, f.assetID); len(got) != 2 || got[0] != "credit 0.001 at 50" || got[1] != "credit 0.0005 at 70" {
		t.Fatalf("adjustments = %q, want each top-up counted once", got)
	}
	if got := f.balance(t, f.assetID); !got.Equal(decimal.RequireFromString("0.0015")) {
		t.Fatalf("balance = %s, want the custody", got)
	}
}

// XRPL's opening balance cannot be proven from history, so its gate never opens alone: the first Count opens it.
func TestTheFirstCountOpensAnUnprovenXRPLTreasury(t *testing.T) {
	t.Parallel()
	f := seedTreasuryNetwork(t, xrplTreasury)
	f.record(t, treasuryTransaction{position: 10, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "296.99994"},
	}})
	f.readXRPLTreasury(t, 311_999_890, 15)
	f.completeHistory(t, 1, f.assetID)
	f.drain(t)
	f.requireReason(t, f.assetID, "history_unproven")
	f.readTreasury(t, f.assetID, 50, "311.99989")
	if _, err := f.countTreasury(t, f.assetID, 50, "311.99989"); err != nil {
		t.Fatalf("count: %v", err)
	}
	if status := f.status(t, f.assetID); !status.Counted || status.Reason != nil {
		t.Fatalf("status = %+v, want counted since the Count", status)
	}
	handler := publicapi.NewTreasuryHandler(f.db, map[uuid.UUID]treasurycustody.PayoutCeiling{
		f.blockchainID: {Fee: bigInt(12), TokenFee: bigInt(12), LedgerFee: bigInt(12)},
	}, PostingPaths())
	// The 1 XRP reserve is custody that no payout can spend.
	if body := string(getTreasury(t, handler)); !strings.Contains(body, `"payable":"310.999878"`) {
		t.Fatalf("overview = %s, want the spendable 310.99989 less the fee payable", body)
	}
	spend, _ := f.record(t, treasuryTransaction{position: 60, pending: true, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "-1"},
	}})
	f.drain(t)
	if got := f.posted(t, spend); len(got) != 1 {
		t.Fatalf("postings of the later spend = %q, want the branch to post it", got)
	}
	if incidents := f.incidents(t); len(incidents) != 1 || incidents[0].TransactionID != spend {
		t.Fatalf("incidents = %+v, want the spend above the Count raised", incidents)
	}
	if got := f.balance(t, f.assetID); !got.Equal(decimal.RequireFromString("310.99989")) {
		t.Fatalf("balance = %s, want the counted 311.99989 less 1", got)
	}
}

// Effects are stored lowercase and the main wallet in EIP-55: after its first Count EVM counts like Tron.
func TestEVMCountsOutsideMovementsAfterItsFirstCount(t *testing.T) {
	t.Parallel()
	network := treasuryNetwork{
		namespace: "eip155", reference: "11155111", decimals: 18,
		treasury: "0xdb3D8F08b815FA39900935C33A337Ac6BfbbcAbA", ours: "0x2D23690a2960674D90E421DC123ed6FF022d5102",
		foreign: "0x3333333333333333333333333333333333333333",
	}
	f := seedTreasuryNetwork(t, network)
	stored := func(address string) string { return lowerASCII(address) }
	f.record(t, treasuryTransaction{position: 10, effects: []treasuryEffect{
		{address: stored(network.treasury), amount: "0.337384327759544285"},
	}})
	f.drain(t)
	f.requireReason(t, f.assetID, "needs_count")
	if !f.balance(t, f.assetID).IsZero() {
		t.Fatal("EVM posted its treasury before any Count")
	}
	f.readTreasury(t, f.assetID, 50, "0.337384327759544285")
	if _, err := f.countTreasury(t, f.assetID, 50, "0.337384327759544285"); err != nil {
		t.Fatalf("count: %v", err)
	}
	credit, _ := f.record(t, treasuryTransaction{position: 60, pending: true, effects: []treasuryEffect{
		{address: stored(network.treasury), amount: "0.5"},
	}})
	spend, _ := f.record(t, treasuryTransaction{position: 70, pending: true, effects: []treasuryEffect{
		{address: stored(network.treasury), amount: "-0.1"},
		{address: stored(network.treasury), amount: "-0.000021", fee: true},
	}})
	f.drain(t)
	if got := f.posted(t, credit); len(got) != 1 {
		t.Fatalf("postings of the outside credit = %q, want one", got)
	}
	if got := f.posted(t, spend); len(got) != 2 {
		t.Fatalf("postings of the outside spend = %q, want its debit and its fee", got)
	}
	if incidents := f.incidents(t); len(incidents) != 1 || incidents[0].TransactionID != spend {
		t.Fatalf("incidents = %+v, want the outside spend raised", incidents)
	}
	if got := f.balance(t, f.assetID); !got.Equal(decimal.RequireFromString("0.737363327759544285")) {
		t.Fatalf("balance = %s, want the count plus 0.5 less 0.100021", got)
	}

	// Our other address, tracked since a sweep's link posted it, moves its money to the treasury outside Fiatless:
	// its debit posts beside the treasury's credit, or the ledger counts the 2 twice.
	tracked, _ := f.record(t, treasuryTransaction{position: 75, effects: []treasuryEffect{
		{address: stored(network.ours), amount: "2"},
	}})
	f.postAsOurs(t, tracked)
	recovered, _ := f.record(t, treasuryTransaction{position: 80, pending: true, effects: []treasuryEffect{
		{address: stored(network.ours), amount: "-2"}, {address: stored(network.treasury), amount: "2"},
	}})
	f.drain(t)
	if got := f.posted(t, recovered); len(got) != 2 {
		t.Fatalf("postings of the recovery = %q, want our address's debit and the treasury's credit", got)
	}
	if got := f.balance(t, f.assetID); !got.Equal(decimal.RequireFromString("2.737363327759544285")) {
		t.Fatalf("balance = %s, want the 2 counted once", got)
	}
}

func lowerASCII(value string) string {
	out := []byte(value)
	for index, char := range out {
		if char >= 'A' && char <= 'Z' {
			out[index] = char + 'a' - 'A'
		}
	}
	return string(out)
}

// Tests run as the schema owner; the reader, the worker and the Count run as fiatless_runtime.
func TestTheCustodyAndTheCountRunAsTheRuntimeRole(t *testing.T) {
	t.Parallel()
	f := seedTreasuryNetwork(t, tronTreasury)
	f.record(t, treasuryTransaction{position: 10, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "8"},
	}})
	f.block(t, 50)
	request := f.countRequest(t, f.assetID, 50, "8")
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := treasurycustody.Record(t.Context(), runtime, treasurycustody.Reading{
			BlockchainID: f.blockchainID, ChainAssetID: f.assetID, Position: 50, BlockHash: f.blockHash(50),
			Source: treasurycustody.SourceNode, TreasuryBalance: "8", StakedBalance: "3",
		}); err != nil {
			t.Fatalf("record as the runtime role: %v", err)
		}
		if err := treasurycustody.EvaluateDue(
			t.Context(), runtime, f.blockchainID, PostingPaths(), f.processor.reorgDepth); err != nil {
			t.Fatalf("evaluate as the runtime role: %v", err)
		}
		if _, err := ops.CountTreasury(t.Context(), runtime, request, PostingPaths()); err != nil {
			t.Fatalf("count as the runtime role: %v", err)
		}
	})
	if got := f.evaluation(t, f.assetID); got.Reason != nil || got.Counted == nil || *got.Counted != "0" {
		t.Fatalf("evaluation = %+v, want the runtime role's", got)
	}
	testutil.WithPostgresRole(t, f.db, testutil.PostgresAdminRole, func(admin *gorm.DB) {
		var counts, readings int64
		if err := admin.Raw(`SELECT (SELECT count(*) FROM treasury_counts), (SELECT count(*) FROM treasury_custody)`).
			Row().Scan(&counts, &readings); err != nil || counts != 1 || readings != 1 {
			t.Fatalf("the console read %d counts and %d readings (%v), want one each", counts, readings, err)
		}
		err := admin.Exec(`UPDATE treasury_custody SET treasury_balance = 9`).Error
		assertPostgresRefusal(t, err, "42501", "permission denied for table treasury_custody")
	})
}

// Two operators on one gap: the second waits for the first's lock and finds its count.
func TestRacingCountsGiveCountStale(t *testing.T) {
	t.Parallel()
	f := seedTreasuryNetwork(t, legacyTreasury)
	f.readTreasury(t, f.assetID, 50, "5")
	first, second := f.countRequest(t, f.assetID, 50, "5"), f.countRequest(t, f.assetID, 50, "5")

	held := f.db.Begin()
	t.Cleanup(func() { held.Rollback() })
	if _, err := ops.CountTreasury(t.Context(), held, first, PostingPaths()); err != nil {
		t.Fatalf("first count: %v", err)
	}
	result := make(chan error, 1)
	go func() {
		_, err := ops.CountTreasury(context.Background(), f.db, second, PostingPaths())
		result <- err
	}()
	waitForLockWait(t, f.db)
	if err := held.Commit().Error; err != nil {
		t.Fatalf("commit the first count: %v", err)
	}
	select {
	case err := <-result:
		requireCountRefusal(t, err, ops.CountStale, "")
	case <-time.After(30 * time.Second):
		t.Fatal("the second count never returned")
	}
	if got := f.adjustments(t, f.assetID); len(got) != 1 {
		t.Fatalf("adjustments = %q, want one", got)
	}
}

// Any lock: without the count lock the writer still queues, behind the held transaction's rows. From pg_locks, as
// another role's wait event is hidden.
func waitForLockWait(t *testing.T, db *gorm.DB) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		var waiting int64
		if err := db.Raw(`
			SELECT count(*) FROM pg_locks AS lock JOIN pg_stat_activity AS session ON session.pid = lock.pid
			 WHERE NOT lock.granted AND session.datname = current_database()`).
			Row().Scan(&waiting); err != nil {
			t.Fatalf("read pg_locks: %v", err)
		}
		if waiting > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("nothing waited behind the held count")
}

// A Count holds the lock the branch takes: the branch waits, then reads the new pin and leaves what it covers.
func TestTheBranchWaitsForACountAndReadsItsPin(t *testing.T) {
	t.Parallel()
	f := seedTreasuryNetwork(t, tronTreasury)
	f.readTreasury(t, f.assetID, 20, "0")
	mustExec(t, f.db, `INSERT INTO treasury_funding_gates (blockchain_id, chain_asset_id, opened_position)
		VALUES (?, ?, 20)`, f.blockchainID, f.assetID)
	pending, _ := f.record(t, treasuryTransaction{position: 60, pending: true, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "5"},
	}})

	// The Count's writes, held open: its lock, its adjustment and its pin above the pending movement.
	held := f.db.Begin()
	t.Cleanup(func() { held.Rollback() })
	if err := treasurycustody.LockExclusive(held, f.blockchainID); err != nil {
		t.Fatal(err)
	}
	auditID, consoleID := uuid.New(), f.consoleAudit(t, f.assetID, 70, "5")
	for _, statement := range []string{
		`INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, occurred_at)
		 VALUES (@audit, 'admin_user', 'operator:test', 'treasury.count', 'chain_asset', 'x', clock_timestamp())`,
		`INSERT INTO ledger_accounts (id, blockchain_id, chain_asset_id) VALUES (gen_random_uuid(), @network, @asset)`,
		`INSERT INTO ledger_postings (id, ledger_account_id, blockchain_id, chain_asset_id, direction,
		     amount, role, source_type, audit_event_id, created_by, effective_at)
		 SELECT @posting, account.id, @network, @asset, 'credit', 5, 'adjustment', 'operator_adjustment', @audit,
		        'operator:test', clock_timestamp()
		   FROM ledger_accounts account WHERE account.chain_asset_id = @asset`,
		`INSERT INTO treasury_counts (blockchain_id, chain_asset_id, position, custody_balance, counted, gap, posting_id,
		     audit_event_id, console_audit_event_id, reason, created_by)
		 VALUES (@network, @asset, 70, 5, 0, 5, @posting, @audit, @console, 'counted by hand', 'owner@example.test')`,
	} {
		if err := held.Exec(statement, map[string]any{
			"audit": auditID, "network": f.blockchainID, "asset": f.assetID, "posting": postingIDFor(auditID),
			"console": consoleID,
		}).Error; err != nil {
			t.Fatalf("hold the count: %v", err)
		}
	}

	result := make(chan error, 1)
	go func() {
		_, err := Drain(context.Background(), f.processor, f.blockchainID, f.stream, 200)
		result <- err
	}()
	waitForLockWait(t, f.db)
	if err := held.Commit().Error; err != nil {
		t.Fatalf("commit the count: %v", err)
	}
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("drain: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the drain never returned")
	}
	if got := f.posted(t, pending); len(got) != 0 {
		t.Fatalf("the branch posted %q below the pin it waited for", got)
	}
	if got := f.balance(t, f.assetID); !got.Equal(decimal.NewFromInt(5)) {
		t.Fatalf("balance = %s, want the count's 5 alone", got)
	}
}

func postingIDFor(auditID uuid.UUID) uuid.UUID {
	return uuid.NewSHA1(auditID, []byte("posting"))
}
