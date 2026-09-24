package confirmationworker

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"fiatless/internal/ops"
	"fiatless/internal/routes/publicapi"
	"fiatless/internal/testutil"
	"fiatless/internal/treasurycustody"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// The console's row for the person, written before its door calls the Count.
func (f *treasuryFixture) consoleAudit(t *testing.T) uuid.UUID {
	t.Helper()
	id := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, occurred_at)
		VALUES (?, 'admin_user', 'owner@example.test', 'admin_console.treasury.count', 'chain_asset', ?,
		        clock_timestamp())`, id, f.assetID.String())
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
		NetworkID: f.blockchainID, ChainAssetID: asset, Position: position, ExpectedGap: gap,
		Reason: "topped up from the exchange", ConsoleAuditEventID: f.consoleAudit(t), Operator: "operator:test",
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
		  FROM project_asset_postings AS posting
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
	f := seedTreasuryNetwork(t, tronTreasury)
	before, _ := f.record(t, treasuryTransaction{position: 10, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "100"},
	}})
	f.readTreasury(t, f.assetID, 50, "100")
	f.requireIdle(t)
	if got := f.evaluation(t, f.assetID); !got.Evaluated || got.Reason != nil || got.Counted == nil || *got.Counted != "0" {
		t.Fatalf("evaluation = %+v, want settled with nothing counted", got)
	}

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

	f.drain(t)
	f.requireIdle(t)
	if got := f.posted(t, before); len(got) != 0 {
		t.Fatalf("the branch posted %q below the pin", got)
	}
	if got := f.balance(t, f.assetID); !got.Equal(decimal.NewFromInt(100)) {
		t.Fatalf("balance = %s, want the 100 counted once", got)
	}

	after, _ := f.record(t, treasuryTransaction{position: 60, pending: true, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "7"},
	}})
	f.drain(t)
	if got := f.posted(t, after); len(got) != 1 {
		t.Fatalf("postings above the pin = %q, want the branch to post the 7", got)
	}
	if got := f.balance(t, f.assetID); !got.Equal(decimal.NewFromInt(107)) {
		t.Fatalf("balance = %s, want 100 + 7", got)
	}
	f.readTreasury(t, f.assetID, 70, "107")
	f.requireIdle(t)
	if got := f.evaluation(t, f.assetID); got.Reason != nil || got.Counted == nil || *got.Counted != "107" {
		t.Fatalf("evaluation = %+v, want the counted 100 and the posted 7 at 70", got)
	}
	_, err = f.countTreasury(t, f.assetID, 70, "1")
	requireCountRefusal(t, err, ops.CountNothingToCount, "")
}

func TestTheCountRefusesWhatItCannotCount(t *testing.T) {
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
		f.readTreasury(t, f.assetID, 60, "6")
		replayed := request
		replayed.Position, replayed.ExpectedGap = 60, "1"
		if _, err := ops.CountTreasury(t.Context(), f.db, replayed, PostingPaths()); !errors.Is(err, ops.ErrInvalidCount) {
			t.Fatalf("count backed by a spent row = %v, want invalid", err)
		}
	})
}

// On a gate the catch-up opened, a Count credits what no history showed and moves only the pin.
func TestACountBelowAnOpenGateOnlyMovesThePin(t *testing.T) {
	f := seedTreasuryNetwork(t, tronTreasury)
	f.record(t, treasuryTransaction{position: 10, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "100"},
	}})
	f.completeHistory(t, 1, f.assetID)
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
	f.drain(t)
	if got := f.balance(t, f.assetID); !got.Equal(decimal.NewFromInt(130)) {
		t.Fatalf("balance = %s, want 130", got)
	}
}

// A legacy Bitcoin treasury has no branch: each outside top-up is a new gap, counted again; no gate opens.
func TestAFamilyWithoutTheBranchCountsEachTopUp(t *testing.T) {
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
	mustExec(t, f.db, `
		INSERT INTO chain_signer_bindings (
			blockchain_id, signer_profile, derivation_scheme, coin_type, main_address,
			main_derivation_path, activated_at, created_by, change_reason
		) VALUES (?, 'local', 'xrpl', 144, ?, 'm/44h/144h/0h/0/0', now(), 'test', 'fixture')`,
		f.blockchainID, f.network.treasury)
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
	f := seedTreasuryNetwork(t, tronTreasury)
	f.record(t, treasuryTransaction{position: 10, effects: []treasuryEffect{
		{address: f.network.treasury, amount: "8"},
	}})
	f.block(t, 50)
	request := f.countRequest(t, f.assetID, 50, "8")
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := treasurycustody.Record(t.Context(), runtime, treasurycustody.Reading{
			BlockchainID: f.blockchainID, ChainAssetID: f.assetID, Position: 50, BlockHash: f.blockHash(50),
			Source: treasurycustody.SourceNode, TreasuryBalance: "8",
		}); err != nil {
			t.Fatalf("record as the runtime role: %v", err)
		}
		if err := treasurycustody.EvaluateDue(t.Context(), runtime, f.blockchainID, PostingPaths()); err != nil {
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

// Any lock: without the count lock the writer still queues, behind the held transaction's rows.
func waitForLockWait(t *testing.T, db *gorm.DB) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		var waiting int64
		if err := db.Raw(`
			SELECT count(*) FROM pg_stat_activity
			 WHERE datname = current_database() AND wait_event_type = 'Lock'`).
			Row().Scan(&waiting); err != nil {
			t.Fatalf("read pg_stat_activity: %v", err)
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
	auditID, consoleID := uuid.New(), f.consoleAudit(t)
	for _, statement := range []string{
		`INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, occurred_at)
		 VALUES (@audit, 'admin_user', 'operator:test', 'treasury.count', 'chain_asset', 'x', clock_timestamp())`,
		`INSERT INTO project_asset_accounts (id, blockchain_id, chain_asset_id) VALUES (gen_random_uuid(), @network, @asset)`,
		`INSERT INTO project_asset_postings (id, project_asset_account_id, blockchain_id, chain_asset_id, direction,
		     amount, raw_amount, role, source_type, audit_event_id, created_by, effective_at)
		 SELECT @posting, account.id, @network, @asset, 'credit', 5, '5', 'adjustment', 'operator_adjustment', @audit,
		        'operator:test', clock_timestamp()
		   FROM project_asset_accounts account WHERE account.chain_asset_id = @asset`,
		`INSERT INTO treasury_counts (blockchain_id, chain_asset_id, position, treasury_custody, counted, gap, posting_id,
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
