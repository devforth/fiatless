package xrploutbound

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The treasury read for its reserve is its custody too: its whole balance at the validated ledger.
func TestAReserveReadingRecordsTheTreasurysCustody(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	node := &reserveNode{balance: 311_999_890}
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := NewStore(runtime)
		if err != nil {
			t.Fatal(err)
		}
		observer, err := NewReserveObserver(store, node, treasuryAddress, []uuid.UUID{f.blockchainID})
		if err != nil {
			t.Fatal(err)
		}
		if err := observer.Refresh(context.Background()); err != nil {
			t.Fatalf("read the treasury: %v", err)
		}
	})
	if got := f.scalar(t, `
		SELECT position || '/' || trim_scale(treasury_balance) || '/' || source || '/' || (block_hash IS NULL)
		  FROM treasury_custody WHERE blockchain_id = ? AND chain_asset_id = ?`,
		f.blockchainID, f.assetID); got != "901/311.99989/node/true" {
		t.Fatalf("custody = %s, want 901/311.99989/node/true", got)
	}
}

// Reads the treasury as the lane named does it: the observer where no payout lane runs, else the payout lane.
func (f *fixture) readTreasuryAs(t *testing.T, lane string, node Node) error {
	t.Helper()
	var err error
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, storeErr := NewStore(runtime)
		if storeErr != nil {
			t.Fatal(storeErr)
		}
		if lane == "observer" {
			observer, observerErr := NewReserveObserver(store, node, treasuryAddress, []uuid.UUID{f.blockchainID})
			if observerErr != nil {
				t.Fatal(observerErr)
			}
			err = observer.Refresh(context.Background())
			return
		}
		worker, workerErr := NewWorker(store, node, f.signer, WorkerConfig{
			Owner: "xrpl-custody", ProviderID: "rippled", NetworkIDs: []uuid.UUID{f.blockchainID},
			LeaseDuration: LeaseDuration, LedgerWindow: 20, FeeDrops: testFeeDrops,
		})
		if workerErr != nil {
			t.Fatal(workerErr)
		}
		err = worker.ProcessNext(context.Background())
	})
	return err
}

// position/balance/source/no block hash, or "none".
func (f *fixture) custodyOf(t *testing.T, assetID uuid.UUID) string {
	t.Helper()
	return f.scalar(t, `
		SELECT COALESCE((
		    SELECT position || '/' || trim_scale(treasury_balance) || '/' || source || '/' || (block_hash IS NULL)
		      FROM treasury_custody WHERE blockchain_id = ? AND chain_asset_id = ?), 'none')`,
		f.blockchainID, assetID)
}

// An issued currency's custody is the treasury's own line at the validated ledger, whichever lane reads the treasury.
func TestTheTreasurysIssuedLineIsItsCustody(t *testing.T) {
	t.Parallel()
	for name, testCase := range map[string]struct {
		line TrustLine
		want string
	}{
		"a balance held":          {line: TrustLine{Present: true, Balance: "1234.5", Limit: "1000000"}, want: "1234.5"},
		"rippled's exponent form": {line: TrustLine{Present: true, Balance: "1000000000000000e-3", Limit: "1e16"}, want: "1000000000000"},
		"a balance owed":          {line: TrustLine{Present: true, Balance: "-5", Limit: "0"}, want: "0"},
		"no line":                 {line: TrustLine{}, want: "0"},
	} {
		for _, lane := range []string{"observer", "payout lane"} {
			t.Run(name+", "+lane, func(t *testing.T) {
				f := newIssuedFixture(t, false)
				// Nothing due: the read is the treasury's own.
				mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = now() + interval '1 hour'`)
				line := testCase.line
				line.ObservedLedger = 950
				node := &issuedNode{
					account: AccountState{Sequence: 7, ValidatedLedger: 900, BalanceDrops: 50_000_000, OwnerCount: 1},
					line:    line,
				}
				if err := f.readTreasuryAs(t, lane, node); err != nil {
					t.Fatalf("read the treasury: %v", err)
				}
				if got, want := f.custodyOf(t, f.issuedAssetID), "950/"+testCase.want+"/node/true"; got != want {
					t.Fatalf("USD custody = %s, want %s", got, want)
				}
				if got := f.custodyOf(t, f.assetID); got != "900/50/node/true" {
					t.Fatalf("XRP custody = %s, want 900/50/node/true", got)
				}
				if asked := treasuryAddress + "|USD|" + issuerAddress; !slices.Equal(node.asked, []string{asked}) {
					t.Fatalf("asked %v, want the treasury's USD line once: %s", node.asked, asked)
				}
			})
		}
	}
}

// A due payout's gate reads the line custody just read, not the node a second time.
func TestAPayoutCycleReadsTheTreasurysLineOnce(t *testing.T) {
	t.Parallel()
	f := newIssuedFixture(t, false)
	node := &issuedNode{
		// The reserve cannot fund the fee, so the payout waits and the cycle reads no other line.
		account: AccountState{Sequence: 7, ValidatedLedger: 900, BalanceDrops: 12_000_000 + testFeeDrops - 1, OwnerCount: 1},
		line:    TrustLine{Present: true, Balance: exactIssuedAmount, Limit: "20000000000000000", ObservedLedger: 950},
	}
	if err := f.readTreasuryAs(t, "payout lane", node); err != nil {
		t.Fatalf("a payout cycle: %v", err)
	}
	f.assertWaiting(t, f.withdrawalID)
	if asked := treasuryAddress + "|USD|" + issuerAddress; !slices.Equal(node.asked, []string{asked}) {
		t.Fatalf("asked %v, want the treasury's USD line once", node.asked)
	}
	if got := f.custodyOf(t, f.issuedAssetID); got != "950/"+exactIssuedAmount+"/node/true" {
		t.Fatalf("USD custody = %s, want the line's %s at 950", got, exactIssuedAmount)
	}
}

// The issuer creates its own currency: it holds none on a line, and nothing reads one.
func TestAnIssuingTreasuryReadsNoCustodyOfItsOwnCurrency(t *testing.T) {
	t.Parallel()
	f := newIssuedFixtureOf(t, treasuryAddress, false)
	node := &issuedNode{
		account: AccountState{Sequence: 7, ValidatedLedger: 900, BalanceDrops: 50_000_000, OwnerCount: 1},
		line:    TrustLine{Present: true, Balance: "5", Limit: "10", ObservedLedger: 950},
	}
	if err := f.readTreasuryAs(t, "observer", node); err != nil {
		t.Fatalf("read the treasury: %v", err)
	}
	if got := f.custodyOf(t, f.issuedAssetID); got != "none" || len(node.asked) != 0 {
		t.Fatalf("custody = %s after asking %v, want none and nothing asked", got, node.asked)
	}
}

// Fails the named currency's line and answers the rest.
type lineFailingNode struct {
	*issuedNode
	currency string
}

func (n lineFailingNode) TrustLine(ctx context.Context, address, currency, issuer string) (TrustLine, error) {
	if currency == n.currency {
		return TrustLine{}, errors.New("account_lines timed out")
	}
	return n.issuedNode.TrustLine(ctx, address, currency, issuer)
}

// Answers every line but the payout destination's.
type destinationLineNode struct {
	*issuedNode
	err error
}

func (n *destinationLineNode) TrustLine(ctx context.Context, address, currency, issuer string) (TrustLine, error) {
	if address == destinationAddress && n.err != nil {
		return TrustLine{}, n.err
	}
	return n.issuedNode.TrustLine(ctx, address, currency, issuer)
}

// An unreadable destination line spends nothing; a destination with no account is an answer and spends it. As runtime.
func TestAnUnreadableDestinationLineSpendsNoAttempt(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, want string
		err        error
	}{
		{"the read times out", "queued/0/trust_line_unavailable", errors.New("account_lines timed out")},
		{"the destination has no account", "queued/1/trust_line_account_not_found",
			fmt.Errorf("%w: XRPL account_lines failed: actNotFound", ErrAccountNotFound)},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newIssuedFixture(t, false)
			mustExec(t, f.db, `UPDATE withdrawals SET max_attempts = 1 WHERE id = ?`, f.withdrawalID)
			mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = now() + interval '1 hour' WHERE id = ?`,
				f.fixture.withdrawalID)
			node := &destinationLineNode{err: test.err, issuedNode: &issuedNode{
				account: AccountState{Sequence: 7, ValidatedLedger: 900, BalanceDrops: 50_000_000, OwnerCount: 1},
				line:    TrustLine{Present: true, Balance: exactIssuedAmount, Limit: "20000000000000000", ObservedLedger: 950},
			}}
			testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				store, err := NewStore(runtime)
				if err != nil {
					t.Fatal(err)
				}
				worker, err := NewWorker(store, node, f.signer, WorkerConfig{
					Owner: "xrpl-lines", ProviderID: "rippled", NetworkIDs: []uuid.UUID{f.blockchainID},
					LeaseDuration: LeaseDuration, LedgerWindow: 20, FeeDrops: testFeeDrops,
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := worker.ProcessNext(context.Background()); err == nil ||
					!strings.Contains(err.Error(), test.err.Error()) {
					t.Fatalf("the first cycle = %v, want the destination line's error", err)
				}
				for cycle := 1; cycle < 12; cycle++ {
					_ = worker.ProcessNext(context.Background())
				}
				if got := f.scalar(t, `SELECT status || '/' || attempt_count || '/' || last_error
					  FROM withdrawals WHERE id = ?`, f.withdrawalID); got != test.want {
					t.Fatalf("after 12 cycles the payout is %s, want %s", got, test.want)
				}
				if test.want != "queued/0/trust_line_unavailable" {
					return
				}
				node.err = nil
				if err := worker.ProcessNext(context.Background()); err != nil {
					t.Fatalf("the node answers again: %v", err)
				}
				if got := f.scalar(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
					f.withdrawalID); got != "broadcast/1" {
					t.Fatalf("status/attempts once the node answers = %s, want broadcast/1", got)
				}
			})
		})
	}
}

// One currency's line that cannot be read holds back no other currency's custody, and no payout.
func TestAnUnreadableLineStopsNoOtherCustodyAndNoPayout(t *testing.T) {
	t.Parallel()
	for _, lane := range []string{"observer", "payout lane"} {
		t.Run(lane, func(t *testing.T) {
			f := newIssuedFixture(t, false)
			eur, revision := f.admitIssued(t, "EUR", issuerAddress)
			// The lines are read in asset order: the first one read fails.
			failing, failingID, other := "USD", f.issuedAssetID, eur
			if bytes.Compare(eur[:], f.issuedAssetID[:]) < 0 {
				failing, failingID, other = "EUR", eur, f.issuedAssetID
			}
			// The USD payout is not due; an XRP payout is, on the live revision.
			mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = now() + interval '1 hour'`)
			payout := uuid.New()
			mustExec(t, f.db, `
				INSERT INTO withdrawals (
					id, blockchain_id, chain_asset_id, allowlist_revision, amount, raw_amount,
					destination_type, destination_address, destination_tag, fee_policy, status, max_attempts,
					next_attempt_at, requested_by, created_at, updated_at, external_id
				) VALUES (?, ?, ?, ?, 12.5, '12.5', 'address', ?, 42, 'normal', 'queued', 10,
					now(), 'xrpl-test', now(), now(), gen_random_uuid()::text)`,
				payout, f.blockchainID, f.assetID, revision, destinationAddress)
			node := lineFailingNode{currency: failing, issuedNode: &issuedNode{
				account: AccountState{Sequence: 7, ValidatedLedger: 900, BalanceDrops: 50_000_000, OwnerCount: 1},
				line:    TrustLine{Present: true, Balance: "7", Limit: "100", ObservedLedger: 950},
			}}

			err := f.readTreasuryAs(t, lane, node)
			if got := f.custodyOf(t, other); got != "950/7/node/true" {
				t.Fatalf("custody after the %s line failed = %s, want 950/7/node/true", failing, got)
			}
			if got := f.custodyOf(t, failingID); got != "none" {
				t.Fatalf("%s custody = %s, want none", failing, got)
			}
			if lane == "observer" {
				if err == nil || !strings.Contains(err.Error(), failing) {
					t.Fatalf("the observer's cycle = %v, want the %s line named", err, failing)
				}
				return
			}
			if err != nil {
				t.Fatalf("the payout cycle = %v, want the XRP payout sent", err)
			}
			if got := f.outcome(t, payout); got != "broadcast/1/-/-/2/1" {
				t.Fatalf("the XRP payout = %s, want broadcast/1/-/-/2/1", got)
			}
		})
	}
}
