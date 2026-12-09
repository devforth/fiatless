package evmoutbound

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The treasury sent amount (atomic raw) of the fixture's token to destination in a confirmed transaction the gateway
// did not sign; with an incident naming it, as the treasury branch raises one.
func seedOutflowIncident(t *testing.T, fixture storeFixture, destination, amount, raw string) uuid.UUID {
	t.Helper()
	db, network := fixture.db, fixture.blockchainID
	policy, block, transfer, event := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	blockHash, txHash := "0x"+strings.Repeat("d", 64), "0x"+strings.Repeat("e", 64)
	testutil.MustExec(t, db, `
		INSERT INTO confirmation_policies (id, blockchain_id, version, required_confirmation_count, created_by,
		                                   change_reason, activated_at, created_at)
		VALUES (?, ?, 1, 1, 'repeat-hold-test', 'fixture', now() - interval '1 minute',
		        now() - interval '2 minutes')`, policy, network)
	testutil.MustExec(t, db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
		VALUES (?, ?, 1, ?, ?, now(), 'canonical')`, block, network, blockHash, "0x"+strings.Repeat("1", 64))
	testutil.MustExec(t, db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state, succeeded,
			sender_address, recipient_address, effective_policy_id, effective_policy_version,
			required_confirmation_count, current_confirmation_count, remaining_confirmation_count, progress_percent,
			required_position, processed_position, confirmed_at, confirmation_calculated_at, scanner_stale,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, 1, ?, 'confirmed', true, ?, ?, ?, 1, 1, 1, 0, 100, 1, 1, now(), now(), false,
		          now(), now())`,
		transfer, network, txHash, block, blockHash, testSignerAddress, storeContract, policy)
	testutil.MustExec(t, db, `
		INSERT INTO chain_events (id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
		                          event_key, tx_id, event_kind, source, status, finality, allowlist_revision)
		VALUES (?, ?, ?, 1, ?, ?, ?, ?, 'evm_erc20_transfer', 'node', 'canonical', 'confirmed', 1)`,
		event, network, block, blockHash, transfer, "evm:"+txHash+":transfer", txHash)
	for index, effect := range []struct{ address, amount, raw string }{
		{testSignerAddress, "-" + amount, "-" + raw}, {strings.ToLower(destination), amount, raw},
	} {
		testutil.MustExec(t, db, `
			INSERT INTO chain_effects (id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address,
			                           amount, raw_amount, kind)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?::numeric, ?, 'balance_delta')`,
			uuid.New(), network, event, effect.address, index, fixture.tokenAssetID, effect.address, effect.amount,
			effect.raw)
	}
	meta, wallet := uuid.New(), uuid.New()
	testutil.SeedCustodyRoot(t, db, meta, network, "main")
	testutil.MustExec(t, db, `INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
		VALUES (?, ?, ?, 0, 'm/44''/60''/0''/0/0')`, wallet, testSignerAddress, meta)
	incident := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO treasury_incidents (id, blockchain_id, chain_transaction_id, wallet_id, chain_asset_id, amount, kind)
		VALUES (?, ?, ?, ?, ?, ?::numeric, 'outside_outflow')`,
		incident, network, transfer, wallet, fixture.tokenAssetID, "-"+amount)
	return incident
}

func requireQueuedUnspent(t *testing.T, fixture storeFixture, stage string) {
	t.Helper()
	var state string
	if err := fixture.db.Raw(`SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
		fixture.withdrawalIDs[0]).Scan(&state).Error; err != nil || state != "queued/0" {
		t.Fatalf("%s: the payout is %s (%v), want queued with no attempt spent", stage, state, err)
	}
}

// C-06 on the EVM claim: an outflow an incident names, acknowledged or not, that pays the payout's asset, amount and
// destination holds it; one matching only the amount or only the destination does not; the release door ends it.
func TestAnEVMClaimLeavesAPayoutAnOutflowAlreadyPaidQueued(t *testing.T) {
	for name, outflow := range map[string]struct {
		destination, amount, raw string
		held                     bool
	}{
		"its asset, amount and destination": {storeDestination, "1.25", "1250000", true},
		"its amount only":                   {"0x2D23690a2960674D90E421DC123ed6FF022d5102", "1.25", "1250000", false},
		"its destination only":              {storeDestination, "2", "2000000", false},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := seedStoreFixture(t, fixtureOptions{
				withdrawals: 1, runtimeActivate: -time.Minute, signerActivate: -time.Minute,
			})
			incident := seedOutflowIncident(t, fixture, outflow.destination, outflow.amount, outflow.raw)
			claim := func() (*Execution, error) {
				return fixture.store.claimAllNetworks(t.Context(), "repeat-held-worker", time.Minute)
			}
			if !outflow.held {
				if execution, err := claim(); err != nil || execution.Lease.WithdrawalID != fixture.withdrawalIDs[0] {
					t.Fatalf("claim past an outflow of %s = %+v, %v; want the payout", name, execution, err)
				}
				return
			}
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })
			for _, stage := range []string{"unacknowledged", "acknowledged"} {
				if stage == "acknowledged" {
					testutil.MustExec(t, fixture.db, `UPDATE treasury_incidents SET acknowledged_at = clock_timestamp(),
						acknowledged_by = 'alice', acknowledgement_reason = 'seen' WHERE id = ?`, incident)
				}
				if execution, err := claim(); !errors.Is(err, ErrNoWithdrawal) || execution != nil {
					t.Fatalf("%s: claim = %+v, %v; want the repeated payout left queued", stage, execution, err)
				}
				requireQueuedUnspent(t, fixture, stage)
				logs.Reset()
				fixture.store.namePayoutSendHold(t.Context())
				if want := `msg="` + outbound.RepeatHoldWaiting + `" lane=evm network_id=` + fixture.blockchainID.String(); !strings.
					Contains(logs.String(), want) {
					t.Fatalf("%s: the idle lane logged %q, want %s", stage, logs.String(), want)
				}
			}
			release := releaseDoor(t, fixture.db, fixture.withdrawalIDs[0], "it paid an invoice")
			testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				if _, err := ops.ReleaseRepeatedPayout(context.Background(), runtime, release); err != nil {
					t.Fatalf("release: %v", err)
				}
			})
			if execution, err := claim(); err != nil || execution.Lease.WithdrawalID != fixture.withdrawalIDs[0] {
				t.Fatalf("claim after the release = %+v, %v; want the payout", execution, err)
			}
		})
	}
}

// A repeated payout first in line holds back nothing behind it: the claim passes it by.
func TestAPayoutQueuedBehindARepeatedOneIsClaimed(t *testing.T) {
	t.Parallel()
	fixture := seedStoreFixture(t, fixtureOptions{withdrawals: 1, runtimeActivate: -time.Minute, signerActivate: -time.Minute})
	seedOutflowIncident(t, fixture, storeDestination, "1.25", "1250000")
	behind := uuid.New()
	testutil.MustExec(t, fixture.db, `
		INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, amount,
		                         destination_type, destination_address, fee_policy, status, next_attempt_at,
		                         requested_by, max_attempts, external_id)
		SELECT ?, blockchain_id, chain_asset_id, 2, 'address', destination_address, 'normal',
		       'queued', next_attempt_at + interval '1 second', requested_by, 10, gen_random_uuid()::text
		  FROM withdrawals WHERE id = ?`, behind, fixture.withdrawalIDs[0])
	if execution, err := fixture.store.claimAllNetworks(t.Context(), "behind-worker", time.Minute); err != nil ||
		execution.Lease.WithdrawalID != behind {
		t.Fatalf("claim = %+v, %v; want the payout behind the repeated one", execution, err)
	}
	requireQueuedUnspent(t, fixture, "the repeated payout")
}

// R30-MONEY-1: the EVM claim waits on its signer lane's lock between reading its candidate and writing it; a hold
// committed meanwhile, as Hold sends commits one before the runbook's check, leaves the payout queued.
func TestAnEVMClaimThatReadItsCandidateBeforeAHoldLeavesThePayoutQueued(t *testing.T) {
	t.Parallel()
	for name, hold := range map[string]func(t *testing.T, fixture storeFixture){
		"payout sends": func(t *testing.T, fixture storeFixture) {
			const reason = "dump before the deploy"
			if _, err := ops.SetPayoutSends(context.Background(), fixture.db, ops.PayoutSendHoldRequest{Held: true,
				ConsoleDoor: ops.ConsoleDoor{Operator: "operator:console", Reason: reason,
					ConsoleAuditEventID: testutil.ConsoleAuditEvent(t, fixture.db, "admin_console.payouts.hold",
						"payout_sends", "every network", map[string]any{"held": true, "reason": reason})}}); err != nil {
				t.Fatal(err)
			}
		},
		"recovery": func(t *testing.T, fixture storeFixture) { testutil.OpenRecoveryHold(t, fixture.db) },
		"repeated payout": func(t *testing.T, fixture storeFixture) {
			seedOutflowIncident(t, fixture, storeDestination, "1.25", "1250000")
		},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := seedStoreFixture(t, fixtureOptions{
				withdrawals: 1, runtimeActivate: -time.Minute, signerActivate: -time.Minute,
			})
			ctx := context.Background()
			pool, err := fixture.db.DB()
			if err != nil {
				t.Fatal(err)
			}
			holder, err := pool.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer holder.Close()
			laneKey := "evm-outbound-lane:" + fixture.blockchainID.String() + ":" + testSignerAddress
			if _, err := holder.ExecContext(ctx, `SELECT pg_advisory_lock(hashtextextended($1, 0))`, laneKey); err != nil {
				t.Fatal(err)
			}
			type claimed struct {
				execution *Execution
				err       error
			}
			result := make(chan claimed, 1)
			done := make(chan error, 1)
			go func() {
				execution, err := fixture.store.claimAllNetworks(ctx, "race-worker", time.Minute)
				result <- claimed{execution, err}
				done <- err
			}()
			waitForAdvisoryWaiters(t, fixture.db, 1, done, "the EVM claim")
			hold(t, fixture)
			if _, err := holder.ExecContext(ctx, `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, laneKey); err != nil {
				t.Fatal(err)
			}
			if got := <-result; !errors.Is(got.err, ErrNoWithdrawal) || got.execution != nil {
				t.Fatalf("the claim after the %s hold = %+v, %v; want the payout left queued", name, got.execution,
					got.err)
			}
			requireQueuedUnspent(t, fixture, "after the hold")
		})
	}
}

// The console's Send anyway: its audit row first, as fiatless_admin writes it, then the door that reads it.
func releaseDoor(t *testing.T, db *gorm.DB, withdrawal uuid.UUID, reason string) ops.ReleaseRepeatedPayoutRequest {
	t.Helper()
	return ops.ReleaseRepeatedPayoutRequest{WithdrawalID: withdrawal, ConsoleDoor: ops.ConsoleDoor{
		Operator: "operator:console", Reason: reason, ConsoleAuditEventID: testutil.ConsoleAuditEvent(t, db,
			"admin_console.payouts.release_repeated", "withdrawal", withdrawal.String(), map[string]any{"reason": reason})}}
}
