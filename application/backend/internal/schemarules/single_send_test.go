package schemarules

import (
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// The families whose sends expire: the scanner that proves it, the first scanPast that is proof, and what a later send
// of the same payout signs over signedAs's terms.
var signingWindows = map[string]struct {
	stream string
	proven int64
	later  map[string]any
}{
	"tron": {"live:tron:canonical:v1", 64, map[string]any{
		"tx_hash": strings.Repeat("cd", 32), "tron_expiration": "2099-12-01T00:00:00Z"}},
	"solana": {"live:solana:canonical:v1", 33, map[string]any{
		"tx_hash": strings.Repeat("6", 87), "solana_signed_at_block_height": 100_001, "solana_last_valid_block_height": 100_151}},
	"xrpl": {"live:xrpl:canonical:v1", 2, map[string]any{
		"tx_hash": strings.Repeat("CD", 32), "xrpl_account_sequence": 43, "xrpl_last_ledger_sequence": 1021}},
}

// The family's healthy scanner, past the end of signedAs's window: Tron's by blocks over the first one stamped after
// the expiration, Solana's by block heights, XRPL's by next_position.
func (f *liveFixture) scanPast(t *testing.T, tx *gorm.DB, protocol string, past int64) {
	t.Helper()
	ended := map[string]int64{"tron": 5_000, "solana": 100_150 + 50_000, "xrpl": 1020 - 1}[protocol]
	mustExec(t, tx, `DELETE FROM chain_sync_checkpoints WHERE blockchain_id = ?`, f.blockchainID)
	mustExec(t, tx, `UPDATE chain_blocks SET block_time = '2026-01-01T00:00:00Z' WHERE blockchain_id = ?`, f.blockchainID)
	mustExec(t, tx, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, status, block_time, metadata)
		SELECT gen_random_uuid(), ?, block.position, lpad(block.position::text, 64, '0'), 'fixture-parent', 'canonical',
		       COALESCE((SELECT max(tron_expiration) FROM signed_transaction_intents), now()) + interval '1 second',
		       jsonb_build_object('block_height', block.position - 50000)
		  FROM (SELECT ?::bigint UNION SELECT ?::bigint) AS block(position)`, f.blockchainID, ended, ended+past)
	mustExec(t, tx, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, next_position, last_block_id, last_block_hash, allowlist_revision, version,
			scanner_stale, scanner_lag
		) SELECT gen_random_uuid(), blockchain_id, ?, position + 1, id, block_hash, 1, 1, false, 0
		    FROM chain_blocks WHERE blockchain_id = ? AND position = ?`,
		signingWindows[protocol].stream, f.blockchainID, ended+past)
}

// Whether a payout is signed again turns on this answer: a send may land until its family's healthy scanner is past its
// window by the depth it may rewind, and while it is on chain. A payout that signed nothing has proven nothing.
func TestASendIsGoneOnlyPastItsWindowAndOffTheChain(t *testing.T) {
	t.Parallel()
	f := seedLiveFixture(t)
	withdrawal := f.signingWithdrawal(t, "terms-test")
	mustExec(t, f.db, `ALTER TABLE signed_transaction_intents DROP CONSTRAINT fk_signed_transaction_intents_evm_nonce`)
	type given struct {
		name string
		gone bool
		so   func(t *testing.T, tx *gorm.DB)
	}
	check := func(t *testing.T, protocol string, rows []given) {
		testutil.WithTriggersDisabled(t, f.db, "signed_transaction_intents", func(tx *gorm.DB) {
			for _, row := range rows {
				mustExec(t, tx, `SAVEPOINT given`)
				if err := storeIntent(t, f, tx, withdrawal, protocol, nil); err != nil {
					t.Fatalf("store the %s intent: %v", protocol, err)
				}
				row.so(t, tx)
				var absent bool
				if err := tx.Raw(`SELECT signed_sends_are_provably_absent(?, ?)`, withdrawal, f.blockchainID).
					Scan(&absent).Error; err != nil || absent != row.gone {
					t.Errorf("%s, %s: provably absent = %v (%v), want %v", protocol, row.name, absent, err, row.gone)
				}
				mustExec(t, tx, `ROLLBACK TO SAVEPOINT given`)
			}
		})
	}
	for protocol, window := range signingWindows {
		scanned := func(past int64, then ...func(t *testing.T, tx *gorm.DB)) func(t *testing.T, tx *gorm.DB) {
			return func(t *testing.T, tx *gorm.DB) {
				f.scanPast(t, tx, protocol, past)
				for _, next := range then {
					next(t, tx)
				}
			}
		}
		rows := []given{
			{"never scanned", false, func(*testing.T, *gorm.DB) {}},
			{"scanned to the window's end", false, scanned(0)},
			{"scanned one short of the margin", false, scanned(window.proven - 1)},
			{"scanned past the margin", true, scanned(window.proven)},
			{"on chain", false, scanned(window.proven, func(t *testing.T, tx *gorm.DB) {
				f.recordTransaction(t, tx, "detected", signedAs[protocol].hash)
			})},
			{"on chain once, and reverted", true, scanned(window.proven, func(t *testing.T, tx *gorm.DB) {
				f.recordTransaction(t, tx, "reverted", signedAs[protocol].hash)
			})},
			// The network sorts last, so its transaction is the first after the send's key.
			{"on another network's chain alone", true, scanned(window.proven, func(t *testing.T, tx *gorm.DB) {
				other := &liveFixture{paymentFixture: &paymentFixture{balanceFixture: &balanceFixture{
					blockchainID: uuid.Max, policyID: uuid.New(), policyVersion: f.policyVersion}}}
				mustExec(t, tx, `INSERT INTO blockchains (id, chain_id, name, symbol, network)
					SELECT ?, chain_id, name, symbol, 'mainnet' FROM blockchains WHERE id = ?`, other.blockchainID, f.otherChainID)
				mustExec(t, tx, `INSERT INTO confirmation_policies
					SELECT (jsonb_populate_record(one, jsonb_build_object('id', ?::uuid, 'blockchain_id', ?::uuid))).*
					  FROM confirmation_policies AS one WHERE id = ?`, other.policyID, other.blockchainID, f.policyID)
				other.recordTransaction(t, tx, "detected", signedAs[protocol].hash)
			})},
			{"beside a second send whose window is open", false, scanned(window.proven, func(t *testing.T, tx *gorm.DB) {
				if err := storeIntent(t, f, tx, withdrawal, protocol, window.later); err != nil {
					t.Fatalf("store the second %s intent: %v", protocol, err)
				}
			})},
			// XRPL's position is final by itself; the other two read the block the scanner stands on.
			{"scanned to a block since orphaned", protocol == "xrpl", scanned(window.proven, func(t *testing.T, tx *gorm.DB) {
				mustExec(t, tx, `UPDATE chain_blocks SET status = 'orphaned'
					WHERE id = (SELECT last_block_id FROM chain_sync_checkpoints WHERE blockchain_id = ?)`, f.blockchainID)
			})},
		}
		for _, unhealthy := range testutil.UnhealthyCheckpoints {
			rows = append(rows, given{"scanner " + unhealthy.Name, false, scanned(window.proven, func(t *testing.T, tx *gorm.DB) {
				testutil.SetCheckpoint(t, tx, f.blockchainID, window.stream, unhealthy.Set)
			})})
		}
		if protocol == "tron" {
			rows = append(rows, given{"scanned past a block stamped at the expiration itself", false,
				scanned(window.proven, func(t *testing.T, tx *gorm.DB) {
					mustExec(t, tx, `UPDATE chain_blocks SET block_time = block_time - interval '1 second'
						WHERE blockchain_id = ?`, f.blockchainID)
				})})
		}
		check(t, protocol, rows)
	}
	// Neither has a window, whichever scanner is past whatever.
	for _, protocol := range []string{"evm", "bitcoin"} {
		for scanner, window := range signingWindows {
			check(t, protocol, []given{{"beside a " + scanner + " scanner past its margin", false,
				func(t *testing.T, tx *gorm.DB) { f.scanPast(t, tx, scanner, window.proven) }}})
		}
	}
}

// The recovery pass asks for every payout in flight. On statistics from before a long history, or on none, each one
// inside its window reads no transaction of the network, and each one past it at most the first at or after its key.
func TestAPayoutInFlightIsAskedForWithoutReadingTheNetworksHistory(t *testing.T) {
	t.Parallel()
	const inFlight, history = 20, 3000
	for protocol, window := range signingWindows {
		t.Run(protocol, func(t *testing.T) {
			t.Parallel()
			f := seedLiveFixture(t)
			testutil.WithTriggersDisabled(t, f.db, "signed_transaction_intents", func(tx *gorm.DB) {
				for i := range inFlight {
					withdrawal := f.signingWithdrawal(t, "terms-test")
					// No 0: base58 has none.
					suffix := strings.ReplaceAll(fmt.Sprintf("%05b", i), "0", "2")
					if err := storeIntent(t, f, tx, withdrawal, protocol, map[string]any{
						"tx_hash": signedAs[protocol].hash[len(suffix):] + suffix}); err != nil {
						t.Fatal(err)
					}
				}
			})
			f.recordTransaction(t, f.db, "detected", "first")
			mustExec(t, f.db, `ANALYZE`)
			// Half of it sorts before the payouts' hashes, half after.
			testutil.WithTriggersDisabled(t, f.db, "chain_transactions", func(tx *gorm.DB) {
				mustExec(t, tx, `
					INSERT INTO chain_transactions
					SELECT (jsonb_populate_record(one, jsonb_build_object('id', gen_random_uuid(),
					       'tx_hash', CASE WHEN i % 2 = 0 THEN '0' ELSE 'f' END || lpad(i::text, 63, '0')))).*
					  FROM chain_transactions AS one, generate_series(1, ?) AS i WHERE one.tx_hash = 'first'`, history)
			})
			for _, statistics := range []string{"from before the history", "none"} {
				if statistics == "none" {
					mustExec(t, f.db, clearStatistics)
				}
				for _, past := range []int64{0, window.proven} {
					tx := f.db.Begin()
					f.scanPast(t, tx, protocol, past)
					before := testutil.RowsRead(t, tx, "chain_transactions")
					var absent int64
					if err := tx.Raw(`SELECT count(*) FROM withdrawals WHERE status = 'signing'
						AND signed_sends_are_provably_absent(id, blockchain_id)`).Scan(&absent).Error; err != nil {
						t.Fatal(err)
					}
					read := testutil.RowsRead(t, tx, "chain_transactions") - before
					tx.Rollback()
					want, most := int64(0), int64(0)
					if past > 0 {
						// A row and its index entry each.
						want, most = inFlight, 2*inFlight
					}
					if absent != want || read > most {
						t.Errorf("statistics %s, %d past the window's end: %d of %d provably absent reading %d rows "+
							"of %d, want %d reading %d at most", statistics, past, absent, inFlight, read, history, want, most)
					}
				}
			}
		})
	}
}

// Tron and Solana have no sequence and XRPL takes one transaction for each, so a payout's second signature pays it
// twice unless its first can no longer land, or both spend one XRPL sequence and neither is on chain.
func TestAPayoutIsSignedAgainOnlyOnceItsEarlierSendCannotLand(t *testing.T) {
	t.Parallel()
	f := seedLiveFixture(t)
	const owner = "terms-test"
	withdrawal := f.signingWithdrawal(t, owner)
	soon := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	// What each family signs second, once its first send's window is closed.
	second := map[string]map[string]any{
		"tron":   {"signed_at": time.Now().UTC().Format(time.RFC3339), "tron_expiration": soon},
		"solana": {"solana_signed_at_block_height": 100_183, "solana_last_valid_block_height": 100_283},
		"xrpl":   {"xrpl_account_sequence": 43, "xrpl_last_ledger_sequence": 1041},
	}
	sign := func(t *testing.T, tx *gorm.DB, protocol, hash string, changes ...map[string]any) error {
		terms := map[string]any{"tx_hash": hash, "signed_by": owner, "tron_contract_address": nil, "solana_token_mint": nil}
		if protocol == "solana" {
			terms["solana_rent_lamports"] = 0
		}
		for _, change := range changes {
			maps.Copy(terms, change)
		}
		return storeIntent(t, f, tx, withdrawal, protocol, terms)
	}
	type given struct {
		name     string
		admitted bool
		// What the first send, then the second, signs over the family's own terms.
		first, second map[string]any
		past          int64
		so            func(t *testing.T, tx *gorm.DB)
	}
	for protocol, window := range signingWindows {
		landed := func(state string) func(t *testing.T, tx *gorm.DB) {
			return func(t *testing.T, tx *gorm.DB) { f.recordTransaction(t, tx, state, signedAs[protocol].hash) }
		}
		attempted := func(status string) func(t *testing.T, tx *gorm.DB) {
			return func(t *testing.T, tx *gorm.DB) {
				mustExec(t, tx, `
					INSERT INTO outbound_broadcast_attempts (
						id, signed_transaction_intent_id, withdrawal_id, blockchain_id, attempt_number, attempt_token,
						withdrawal_fencing_token, provider, worker_id, started_at
					) SELECT gen_random_uuid(), id, withdrawal_id, blockchain_id, 1, gen_random_uuid(), 1, 'fixture', ?,
					         clock_timestamp() FROM signed_transaction_intents WHERE withdrawal_id = ?`, owner, withdrawal)
				if status != "started" {
					mustExec(t, tx, `
						UPDATE outbound_broadcast_attempts SET status = ?, completed_at = clock_timestamp(),
						       safe_error_code = 'no_answer' WHERE withdrawal_id = ?`, status, withdrawal)
				}
			}
		}
		rows := []given{
			{name: "at the window's end", past: 0},
			{name: "one short of the margin", past: window.proven - 1},
			{name: "past the margin", past: window.proven, admitted: true},
			{name: "past it, on chain", past: window.proven, so: landed("detected")},
			{name: "past it, on chain once and reverted", past: window.proven, so: landed("reverted"), admitted: true},
		}
		for _, unhealthy := range testutil.UnhealthyCheckpoints {
			rows = append(rows, given{name: "past it, scanner " + unhealthy.Name, past: window.proven,
				so: func(t *testing.T, tx *gorm.DB) {
					testutil.SetCheckpoint(t, tx, f.blockchainID, window.stream, unhealthy.Set)
				}})
		}
		switch protocol {
		case "tron":
			rows = append(rows,
				given{name: "past it by the chain's clock, not by the wall clock", past: window.proven, first: second["tron"]},
				given{name: "past it, a send unanswered", past: window.proven, so: attempted("started")},
				given{name: "past it, a send answered", past: window.proven, so: attempted("ambiguous"), admitted: true})
		case "solana":
			rows = append(rows, given{name: "past it, signed on a block within the margin", past: window.proven,
				second: map[string]any{"solana_signed_at_block_height": 100_182}})
		case "xrpl":
			same := map[string]any{"xrpl_account_sequence": 42}
			rows = append(rows,
				given{name: "at the same sequence, before the window's end", second: same, admitted: true},
				given{name: "at the same sequence, on chain", past: window.proven, second: same, so: landed("detected")},
				given{name: "at the same sequence, on chain once and reverted", past: window.proven, second: same,
					so: landed("reverted"), admitted: true},
				given{name: "at the first one's sequence, a second at another still live", past: window.proven, second: same,
					so: func(t *testing.T, tx *gorm.DB) {
						if err := sign(t, tx, "xrpl", strings.Repeat("EF", 32), second["xrpl"]); err != nil {
							t.Fatalf("the send between: %v", err)
						}
					}})
		}
		for _, row := range rows {
			t.Run(protocol+" "+row.name, func(t *testing.T) {
				tx := f.db.Begin()
				defer tx.Rollback()
				if err := sign(t, tx, protocol, signedAs[protocol].hash, row.first); err != nil {
					t.Fatalf("the first send: %v", err)
				}
				f.scanPast(t, tx, protocol, row.past)
				if row.so != nil {
					row.so(t, tx)
				}
				err := sign(t, tx, protocol, window.later["tx_hash"].(string), second[protocol], row.second)
				if !row.admitted {
					testutil.RequireRefusal(t, err, "55000", "earlier_send_may_land", "a second signature")
				} else if err != nil {
					t.Fatalf("a second signature: %v, want it admitted", err)
				}
			})
		}
	}
}

// Hands a claim back with its attempt and claims the payout again; returns the new claim's fence.
func refundAndClaim(t *testing.T, db *gorm.DB, withdrawal uuid.UUID, owner string) int64 {
	t.Helper()
	mustExec(t, db, `
		UPDATE withdrawals
		   SET status = 'queued', next_attempt_at = clock_timestamp(), attempt_count = attempt_count - 1,
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL, updated_at = clock_timestamp()
		 WHERE id = ?`, withdrawal)
	return testutil.ClaimOutboundWithdrawal(t, db, withdrawal, owner)
}

// The schema trusts Go with who gets an attempt back, so a wrong refund must pay nothing twice: the next claim signs no
// second send while the first may land.
func TestARefundedClaimSignsNoSecondSendThatMayPay(t *testing.T) {
	t.Parallel()
	f := seedLiveFixture(t)
	const owner = "terms-test"
	for protocol, window := range signingWindows {
		t.Run(protocol, func(t *testing.T) {
			withdrawal := f.signingWithdrawal(t, owner)
			terms := map[string]any{"tron_contract_address": nil, "solana_token_mint": nil}
			if protocol == "solana" {
				terms["solana_rent_lamports"] = 0
			}
			if err := storeIntent(t, f, f.db, withdrawal, protocol, terms); err != nil {
				t.Fatalf("the first signature: %v", err)
			}
			maps.Copy(terms, window.later)
			terms["withdrawal_fencing_token"] = refundAndClaim(t, f.db, withdrawal, owner)
			testutil.RequireRefusal(t, storeIntent(t, f, f.db, withdrawal, protocol, terms), "55000",
				"earlier_send_may_land", "a second signature")
		})
	}
}

// Two workers sign one payout at once: the second waits for the first on the payout's row, sees its send, and is refused.
func TestTwoSignaturesOfOnePayoutAtOnceStoreOne(t *testing.T) {
	t.Parallel()
	f := seedLiveFixture(t)
	const owner = "terms-test"
	for protocol, window := range signingWindows {
		t.Run(protocol, func(t *testing.T) {
			withdrawal := f.signingWithdrawal(t, owner)
			terms := map[string]any{"signed_by": owner, "tron_contract_address": nil, "solana_token_mint": nil}
			if protocol == "solana" {
				terms["solana_rent_lamports"] = 0
			}
			first := f.db.Begin()
			defer first.Rollback()
			if err := storeIntent(t, f, first, withdrawal, protocol, terms); err != nil {
				t.Fatalf("the first signature: %v", err)
			}
			terms["tx_hash"] = window.later["tx_hash"]
			if protocol == "xrpl" {
				terms["xrpl_account_sequence"] = 43
			}
			refused := make(chan error, 1)
			go func() { refused <- storeIntent(t, f, f.db, withdrawal, protocol, terms) }()
			waitForLockWaiter(t, f.db)
			if err := first.Commit().Error; err != nil {
				t.Fatal(err)
			}
			testutil.RequireRefusal(t, <-refused, "55000", "earlier_send_may_land", "the second signature")
		})
	}
}
