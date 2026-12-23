package tronoutbound

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// What java-tron answers a simulated transfer the token reverts, as USDT's blacklist or pause does.
var errTokenRevert = fmt.Errorf("%w: REVERT opcode executed", ErrTransferRefused)

// The payout's outcome on one line: status/failure/attempts/intents/active holds/terminal events.
const refusedPayout = `
	SELECT status || '/' || COALESCE(failure_code, '-') || '/' || attempt_count || '/' ||
	       (SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = w.id) || '/' ||
	       (SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = w.id AND status = 'active') || '/' ||
	       COALESCE((SELECT string_agg(event_type, ',' ORDER BY event_type) FROM outbox_events
	                  WHERE aggregate_id = w.id::text
	                    AND event_type IN ('payout.confirmed', 'payout.failed')), '-')
	  FROM withdrawals AS w WHERE id = ?`

// TRX and the token's balanceOf, which a frozen holder still answers.
func (f adoptionFixture) recordCustody(t *testing.T, token trc20Payout) {
	t.Helper()
	for asset, balance := range map[uuid.UUID]string{f.assetID: "50", token.assetID: "500"} {
		if err := treasurycustody.Record(context.Background(), f.db, treasurycustody.Reading{
			BlockchainID: f.blockchainID, ChainAssetID: asset, Position: 1, BlockHash: tronBlockID(1),
			Source: treasurycustody.SourceNode, TreasuryBalance: balance,
		}); err != nil {
			t.Fatalf("record custody: %v", err)
		}
	}
}

// Home's "Ready to pay out", read as the runtime role against the shipped worker's ceilings.
func (f adoptionFixture) payable(t *testing.T, assetID uuid.UUID) string {
	t.Helper()
	value := "not listed"
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := NewStore(runtime)
		if err != nil {
			t.Fatal(err)
		}
		worker, err := NewWorker(store, &treasuryNode{}, f.signer,
			witnessed(shippedTaskConfig(t).WorkerConfig(f.blockchainID)))
		if err != nil {
			t.Fatal(err)
		}
		networks, err := treasurycustody.Overview(context.Background(), runtime, worker.PayoutCeilings())
		if err != nil {
			t.Fatalf("overview: %v", err)
		}
		for _, network := range networks {
			for _, asset := range network.Assets {
				if asset.AssetID == assetID {
					value = asset.Payable
				}
			}
		}
	})
	return value
}

// The real payout lane with the shipped defaults, as the runtime role.
func (f adoptionFixture) shippedWorker(t *testing.T, node *treasuryNode, run func(worker *Worker)) {
	t.Helper()
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := NewStore(runtime)
		if err != nil {
			t.Fatal(err)
		}
		worker, err := NewWorker(store, node, f.signer, witnessed(shippedTaskConfig(t).WorkerConfig(f.blockchainID)))
		if err != nil {
			t.Fatal(err)
		}
		run(worker)
	})
}

func (f adoptionFixture) runShipped(t *testing.T, node *treasuryNode, cycles int) {
	t.Helper()
	f.shippedWorker(t, node, func(worker *Worker) { f.cycle(t, worker, cycles) })
}

func (f adoptionFixture) refusalFixture(t *testing.T) (trc20Payout, string) {
	t.Helper()
	f.seedTreasuryWallet(t)
	token := f.seedTRC20Payout(t)
	f.park(t, f.withdrawalID)
	f.recordCustody(t, token)
	if got := f.payable(t, token.assetID); got != "500" {
		t.Fatalf("premise: payable before any payout = %s, want the custody's 500", got)
	}
	return token, f.text(t, `SELECT destination_address FROM withdrawals WHERE id = ?`, token.withdrawalID)
}

// The issuer froze or paused the token on the treasury: its payout fails by name unsigned, burning no fee, and payable
// reads 0; once the token lets the treasury send again, the next payout pays and payable reads the treasury again.
func TestAPayoutOfATokenThatRefusesTheTreasuryFailsUnsignedAndPayableReadsZero(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	token, _ := f.refusalFixture(t)
	node := &treasuryNode{trx: plentySun, tokens: plentySun, simulate: func(string) error { return errTokenRevert }}
	f.runShipped(t, node, 2)

	if got := f.text(t, refusedPayout, token.withdrawalID); got !=
		"failed/"+treasurycustody.TokenRefusesTreasury+"/1/0/0/payout.failed" {
		t.Fatalf("the payout is %s, want failed by the token's refusal on its first attempt, nothing signed or held", got)
	}
	if node.sent != 0 || node.simulations != 4 {
		t.Fatalf("sent %d and simulated %d times, want no send after the token's price, the transfer, refused twice, "+
			"and the treasury's own refused", node.sent, node.simulations)
	}
	if got := f.payable(t, token.assetID); got != "0" {
		t.Fatalf("payable = %s while the token refuses the treasury, want 0", got)
	}

	node.simulate = nil
	next := f.seedPayout(t, token.assetID, "7.5")
	f.runShipped(t, node, 1)
	if got := f.text(t, `SELECT status FROM withdrawals WHERE id = ?`, next); got != "broadcast" {
		t.Fatalf("the next payout once the token lets the treasury send is %s, want broadcast", got)
	}
	if got := f.payable(t, token.assetID); got != "492.5" {
		t.Fatalf("payable = %s once the token lets the treasury send, want the 500 less the 7.5 in flight", got)
	}
}

// The token refuses only this destination, as a recipient blacklist does: the payout fails by name unsigned and the
// treasury, which may send, keeps its payable. It holds exactly the amount, so the refusal is not the treasury's.
func TestAPayoutToADestinationTheTokenRefusesFailsUnsignedAndKeepsPayable(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	token, destination := f.refusalFixture(t)
	node := &treasuryNode{trx: plentySun, tokens: tokenPayoutAtomic, simulate: func(recipient string) error {
		if recipient == destination {
			return errTokenRevert
		}
		return nil
	}}
	f.runShipped(t, node, 1)

	if got := f.text(t, refusedPayout, token.withdrawalID); got !=
		"failed/"+treasurycustody.TokenRefusesTransfer+"/1/0/0/payout.failed" {
		t.Fatalf("the payout is %s, want failed by the transfer's refusal on its first attempt", got)
	}
	if node.sent != 0 {
		t.Fatalf("sent %d times a transfer the token refuses", node.sent)
	}
	if got := f.payable(t, token.assetID); got != "500" {
		t.Fatalf("payable = %s, want the treasury's 500: the token refused the destination, not the treasury", got)
	}
}

// The treasury's transfer that passes, in the payout itself or after its destination's was refused, lifts a refusal
// recorded before the payout was simulated, never one another worker recorded since at a newer head.
func TestAPassingTronTransferLiftsOnlyARefusalRecordedBeforeIt(t *testing.T) {
	t.Parallel()
	for _, refusesDestination := range []bool{false, true} {
		for _, during := range []bool{false, true} {
			t.Run(fmt.Sprintf("destination refused %t, recorded during it %t", refusesDestination, during), func(t *testing.T) {
				f := newAdoptionFixture(t)
				token, destination := f.refusalFixture(t)
				refuse := func() {
					if err := treasurycustody.RecordTransferRefusal(context.Background(), f.db, f.blockchainID,
						token.assetID); err != nil {
						t.Error(err)
					}
				}
				refuse()
				node := &treasuryNode{trx: plentySun, tokens: plentySun, simulate: func(recipient string) error {
					if during {
						refuse()
					}
					if refusesDestination && recipient == destination {
						return errTokenRevert
					}
					return nil
				}}
				f.runShipped(t, node, 1)
				want := "broadcast/-/1"
				if refusesDestination {
					want = "failed/" + treasurycustody.TokenRefusesTransfer + "/1"
				}
				if got := f.text(t, refusedPayout, token.withdrawalID); !strings.HasPrefix(got, want+"/") {
					t.Fatalf("premise: the payout is %s, want %s", got, want)
				}
				if got := f.scalar(t, `SELECT count(*) FROM treasury_transfer_refusals WHERE chain_asset_id = ?`,
					token.assetID); (got == 1) != during {
					t.Fatalf("%d refusal(s) stand after the treasury's transfer passed, want one kept: %t", got, during)
				}
			})
		}
	}
}

// The gate's reading predates a spend from the treasury: the head refuses the amount while the treasury's own transfer
// passes. The treasury is short, the destination is not refused, so the payout waits refunded and pays once funded.
func TestATRC20PayoutTheTreasuryNoLongerFundsAtTheHeadWaitsWithoutSpendingAnAttempt(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	token, destination := f.refusalFixture(t)
	node := &treasuryNode{trx: plentySun, tokens: plentySun}
	node.simulate = func(recipient string) error {
		if recipient != destination {
			return nil
		}
		node.tokens = tokenPayoutAtomic - 1
		return errTokenRevert
	}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("the cycle = %v, want the claim deferred without failing the cycle", err)
		}
		f.cycle(t, worker, 2)
		if got, want := f.text(t, payoutRow, token.withdrawalID), "queued/0/-/"+treasuryHeldBackCode+"/0"; got != want {
			t.Fatalf("the payout the head can no longer fund is %s, want %s", got, want)
		}
		node.tokens, node.simulate = plentySun, nil
		f.cycle(t, worker, 1)
	})
	if got := f.text(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
		token.withdrawalID); got != "broadcast/1" || node.sent != 1 {
		t.Fatalf("once funded the payout is %s after %d sends, want broadcast/1 after 1", got, node.sent)
	}
}

// The head balance read after a refused transfer, or after the treasury's own refused one, goes unanswered:
// back-pressure, refunded like the simulation's, and nothing blames the treasury.
func TestAnUnansweredHeadBalanceAfterARefusedTransferSpendsNoAttempt(t *testing.T) {
	t.Parallel()
	unavailable := errors.New("rpc error: code = Unavailable desc = connection refused")
	for name, own := range map[string]bool{"the transfer": false, "the treasury's own transfer": true} {
		t.Run(name, func(t *testing.T) {
			f := newAdoptionFixture(t)
			token, destination := f.refusalFixture(t)
			node := &treasuryNode{trx: plentySun, tokens: plentySun}
			node.simulate = func(recipient string) error {
				// The read straight after this answer goes unanswered.
				if own == (recipient != destination) {
					node.tokenErr = unavailable
				}
				if recipient == destination || own {
					return errTokenRevert
				}
				return nil
			}
			f.asRuntime(t, node, func(_ *Store, worker *Worker) {
				if err := worker.ProcessNext(context.Background()); !errors.Is(err, unavailable) {
					t.Fatalf("the cycle = %v, want the unanswered read reported", err)
				}
			})
			if got := f.text(t, payoutRow, token.withdrawalID); got != "queued/0/-/rpc_estimate_failed/0" {
				t.Fatalf("after the unanswered read the payout is %s, want queued/0/-/rpc_estimate_failed/0", got)
			}
			if got := f.payable(t, token.assetID); got != "500" {
				t.Fatalf("payable = %s after the unanswered read, want the custody's 500", got)
			}
		})
	}
}

// The treasury is short at the payout's simulation, then refilled while its own transfer is simulated (a sweep
// landing), or drained so that its own transfer is refused too. The balance is read straight after the refusal, so the
// payout waits refunded, blaming neither the destination nor the treasury.
func TestATRC20PayoutShortAtItsSimulationWaitsWhateverTheTreasurysOwnTransferAnswers(t *testing.T) {
	t.Parallel()
	for name, left := range map[string]int64{"refilled at its own transfer": tokenPayoutAtomic - 1, "drained": 0} {
		t.Run(name, func(t *testing.T) {
			f := newAdoptionFixture(t)
			token, destination := f.refusalFixture(t)
			node := &treasuryNode{trx: plentySun, tokens: plentySun}
			node.simulate = func(recipient string) error {
				if recipient == destination {
					node.tokens = left
					return errTokenRevert
				}
				if node.tokens < 1 {
					return errTokenRevert
				}
				node.tokens = plentySun
				return nil
			}
			f.runShipped(t, node, 1)
			if got, want := f.text(t, payoutRow, token.withdrawalID),
				"queued/0/-/"+treasuryHeldBackCode+"/0"; got != want || node.sent != 0 {
				t.Fatalf("the payout short at its simulation is %s after %d sends, want %s after none",
					got, node.sent, want)
			}
			if got := f.payable(t, token.assetID); got != "500" {
				t.Fatalf("payable = %s, want the custody's 500: nothing refused the treasury", got)
			}
		})
	}
}

// The token refuses this destination, and a spend drains the treasury after its balance was read whole: its own
// transfer is refused for the balance, not by the token, so the payout waits refunded and nothing blames the treasury.
func TestATreasuryDrainedBeforeItsOwnTransferIsNotBlamedForTheTokensRefusal(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	token, destination := f.refusalFixture(t)
	asked := 0
	node := &treasuryNode{trx: plentySun, tokens: tokenPayoutAtomic}
	node.simulate = func(recipient string) error {
		if recipient != destination {
			if node.tokens < 1 {
				return errTokenRevert
			}
			return nil
		}
		if asked++; asked == 2 {
			node.tokens = 0
		}
		return errTokenRevert
	}
	f.runShipped(t, node, 1)
	if got, want := f.text(t, payoutRow, token.withdrawalID),
		"queued/0/-/"+treasuryHeldBackCode+"/0"; got != want || node.sent != 0 || node.simulations != 4 {
		t.Fatalf("the payout whose treasury drained before its own transfer is %s after %d sends and %d simulations, "+
			"want %s after none and the treasury's own transfer asked", got, node.sent, node.simulations, want)
	}
	if got := f.payable(t, token.assetID); got != "500" {
		t.Fatalf("payable = %s, want the custody's 500: the token never refused the treasury", got)
	}
}

// The payout's simulation is refused on a treasury short at its head, and a refill lands before the balance is read:
// the balance holds the amount and the transfer, asked again, passes, so the payout pays on its first attempt.
func TestATRC20PayoutRefusedOnlyBeforeARefillPays(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	token, destination := f.refusalFixture(t)
	refused := false
	node := &treasuryNode{trx: plentySun, tokens: plentySun}
	node.simulate = func(recipient string) error {
		if recipient == destination && !refused {
			refused = true
			return errTokenRevert
		}
		return nil
	}
	f.runShipped(t, node, 1)
	if got := f.text(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
		token.withdrawalID); got != "broadcast/1" || node.sent != 1 || node.simulations != 4 ||
		node.recipients[2] != destination || node.recipients[3] == destination {
		t.Fatalf("the payout refused only before the refill is %s after %d sends and simulations to %v, want "+
			"broadcast/1 after 1 send, the token priced, then the transfer simulated twice and a new holder's once", got, node.sent,
			node.recipients)
	}
}

// A simulation the node does not answer is back-pressure: the payout waits with its attempt refunded, then pays.
func TestAnUnansweredTransferSimulationSpendsNoAttempt(t *testing.T) {
	t.Parallel()
	unavailable := errors.New("rpc error: code = Unavailable desc = connection refused")
	for name, simulate := range map[string]func(string, string) error{
		"the transfer": func(string, string) error { return unavailable },
		"the treasury's own transfer": func(recipient, destination string) error {
			if recipient == destination {
				return errTokenRevert
			}
			return unavailable
		},
		"the transfer asked again": func() func(string, string) error {
			asked := 0
			return func(recipient, destination string) error {
				if recipient != destination {
					return nil
				}
				if asked++; asked == 1 {
					return errTokenRevert
				}
				return unavailable
			}
		}(),
	} {
		t.Run(name, func(t *testing.T) {
			f := newAdoptionFixture(t)
			token, destination := f.refusalFixture(t)
			node := &treasuryNode{trx: plentySun, tokens: plentySun}
			node.simulate = func(recipient string) error { return simulate(recipient, destination) }
			f.shippedWorker(t, node, func(worker *Worker) {
				for range 3 {
					if err := worker.ProcessNext(context.Background()); !errors.Is(err, unavailable) {
						t.Fatalf("a cycle answered %v, want the node's silence reported", err)
					}
					mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp()
						WHERE id = ? AND status = 'queued'`, token.withdrawalID)
				}
			})
			if got := f.text(t, payoutRow, token.withdrawalID); got != "queued/0/-/rpc_estimate_failed/0" {
				t.Fatalf("after three unanswered simulations the payout is %s, want queued/0/-/rpc_estimate_failed/0", got)
			}
			node.simulate = nil
			f.runShipped(t, node, 1)
			if got := f.text(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
				token.withdrawalID); got != "broadcast/1" {
				t.Fatalf("once answered the payout is %s, want broadcast/1", got)
			}
		})
	}
}

// A transfer that simulated cleanly can still succeed on chain with no Transfer: the payout fails, never confirms.
func TestATronSuccessThatMovedNothingSettlesFailed(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	token, _ := f.refusalFixture(t)
	node := &treasuryNode{trx: plentySun, tokens: plentySun}
	f.runShipped(t, node, 1)
	txHash := f.text(t, `SELECT tx_hash FROM signed_transaction_intents WHERE withdrawal_id = ?`, token.withdrawalID)

	// What the real decoder makes of that receipt: the fee and nothing else.
	const feeSun = 345_000 + 300_000
	decoder, err := chaintron.NewDecoder(chaintron.Asset{ChainAssetID: f.assetID, Decimals: 6},
		map[string]chaintron.Asset{token.contract: {ChainAssetID: token.assetID, Decimals: 6}})
	if err != nil {
		t.Fatal(err)
	}
	contract := token.contract
	decoded, err := decoder.Decode(chaintron.Observation{
		TxHash: strings.TrimPrefix(txHash, "0x"), BlockHash: strings.Repeat("5b", 32), BlockNumber: 42,
		ContractType: chaintron.ContractTypeTriggerSmart, From: f.signer.Address(), To: &contract,
		ValueSun: "0", FeeSun: strconv.FormatInt(feeSun, 10), Succeeded: true,
	})
	if err != nil || len(decoded.Events) != 1 || decoded.Events[0].EventKind != chaintron.EventKindTransactionFee {
		t.Fatalf("premise: the decoder made %v (%v) of the receipt, want its fee alone", decoded.Events, err)
	}
	f.observeOutcomeMovingNothing(t, txHash, feeSun)
	f.settleWithShippedDefaults(t)

	if got := f.text(t, refusedPayout, token.withdrawalID); got !=
		"failed/protocol_execution_failed/1/1/0/payout.failed" {
		t.Fatalf("the payout is %s, want failed with its fee posted and nothing else charged", got)
	}
	if got := f.text(t, `SELECT failure_message FROM withdrawals WHERE id = ?`, token.withdrawalID); got !=
		"the transaction succeeded but moved none of the payout's asset" {
		t.Fatalf("the failure reads %q, want it to say the transaction moved nothing", got)
	}
	if _, posted := f.payoutFees(t, token.withdrawalID); posted != "0.645" {
		t.Fatalf("fee posted %s, want the 0.645 TRX the chain burned", posted)
	}
	if got := f.payable(t, token.assetID); got != "500" {
		t.Fatalf("payable = %s, want the custody's 500: nothing left the treasury and nothing is held", got)
	}
}

// The schema refuses what a settlement trusting the receipt alone would write: a Tron principal with no transfer.
func TestTheLedgerRefusesATronPrincipalWithoutItsTransfer(t *testing.T) {
	t.Parallel()
	for name, moved := range map[string]bool{"moved nothing": false, "its transfer": true} {
		t.Run(name, func(t *testing.T) {
			f := newAdoptionFixture(t)
			withdrawalID, txHash := f.sendTRC20WithShippedDefaults(t)
			f.observe(t, txHash, 645_000, true, moved)
			var err error
			testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				err = runtime.Transaction(func(tx *gorm.DB) error {
					postingID := uuid.New()
					for _, statement := range []string{
						`UPDATE withdrawals SET status = 'confirming', updated_at = clock_timestamp(),
						        chain_transaction_id = (SELECT id FROM chain_transactions WHERE tx_hash = @hash),
						        tx_hash = @hash WHERE id = @withdrawal`,
						`INSERT INTO ledger_chain_transaction_roles (chain_transaction_id, blockchain_id, role, created_at)
						 SELECT id, blockchain_id, 'withdrawal', clock_timestamp() FROM chain_transactions
						  WHERE tx_hash = @hash`,
						`INSERT INTO ledger_postings (
						        id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount,
						        role, source_type, withdrawal_id, created_by, effective_at, created_at)
						 SELECT @posting, ledger_account_id, blockchain_id, chain_asset_id, 'debit', amount,
						        'principal', 'withdrawal_settlement', withdrawal_id, 'test',
						        clock_timestamp(), clock_timestamp()
						   FROM withdrawal_reservations WHERE withdrawal_id = @withdrawal AND purpose = 'principal'`,
						`UPDATE withdrawal_reservations SET status = 'consumed', settlement_posting_id = @posting,
						        terminal_at = clock_timestamp(), updated_at = clock_timestamp()
						  WHERE withdrawal_id = @withdrawal AND purpose = 'principal'`,
						`UPDATE withdrawals SET status = 'confirmed', completed_at = clock_timestamp(),
						        updated_at = clock_timestamp() WHERE id = @withdrawal`,
					} {
						if err := tx.Exec(statement, map[string]any{
							"hash": txHash, "withdrawal": withdrawalID, "posting": postingID,
						}).Error; err != nil {
							return err
						}
					}
					return tx.Exec(`SET CONSTRAINTS ALL IMMEDIATE`).Error
				})
			})
			if moved {
				if err != nil {
					t.Fatalf("a principal over its transfer was refused: %v", err)
				}
				return
			}
			testutil.RequireRefusal(t, err, "23514",
				"Tron principal settlement requires exact canonical paired transfer effects",
				"confirm a Tron payout whose transaction moved nothing")
		})
	}
}
