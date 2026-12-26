package ops

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

const (
	tronTreasury    = "TLa2f6VPqDgRE67v1736s7bJ8Ray5wYjU7"
	reboundTreasury = "TQ5NMqJjhpQGK7YJbESKtNCo86PJ89ujio"
	reboundPath     = "m/44'/195'/1'/0/0"
	rebindReason    = "the first start used the staging seed"
)

type rebindFixture struct {
	db             *gorm.DB
	network, asset uuid.UUID
	meta, main     uuid.UUID
}

// A Tron network bound at its first start to tronTreasury, read once holding 100 TRX, that took nothing else.
func newRebindFixture(t *testing.T) rebindFixture {
	t.Helper()
	db := testutilDB(t)
	network, asset := seedTronNetwork(t, db)
	f := rebindFixture{db: db, network: network, asset: asset, meta: uuid.New(), main: uuid.New()}
	testutil.MustExec(t, db, `
		INSERT INTO chain_signer_bindings (blockchain_id, signer_profile, derivation_scheme, coin_type, main_address,
			main_derivation_path, activated_at, created_by, change_reason, created_at)
		VALUES (?, 'local', 'bip44', 195, ?, 'm/44''/195''/0''/0/0', now(), 'application:first-start',
			'initial Tron custody binding', now())`, network, tronTreasury)
	testutil.SeedCustodyRoot(t, db, f.meta, network, tronTreasury)
	testutil.MustExec(t, db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path) VALUES (?, ?, ?, 0, 'm/44''/195''/0''/0/0')`,
		f.main, tronTreasury, f.meta)
	testutil.MustExec(t, db, `
		INSERT INTO treasury_custody (blockchain_id, chain_asset_id, position, source, treasury_balance)
		VALUES (?, ?, 7, 'node', 100)`, network, asset)
	return f
}

// What this process's seed derives instead, as a halt carries it.
func (f rebindFixture) halt() *provisioning.TreasuryHalt {
	return &provisioning.TreasuryHalt{
		BlockchainID: f.network, Network: "tron:0x2b6653dc", Bound: tronTreasury, Derived: reboundTreasury,
		Configured: provisioning.SignerBinding{Profile: "local", DerivationScheme: "bip44", CoinType: 195,
			MainAddress: reboundTreasury, MainDerivationPath: reboundPath},
		Reason: errors.New("main address differs"),
	}
}

// The row the console writes as fiatless_admin right before it calls, age ago by the owner's clock when not now.
func (f rebindFixture) consoleRow(t *testing.T, action string, target uuid.UUID, typed, reason string,
	age time.Duration) uuid.UUID {
	t.Helper()
	id := uuid.New()
	insert := func(writer *gorm.DB) {
		testutil.MustExec(t, writer, `
			INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, after_state, occurred_at)
			VALUES (?, 'admin_user', 'owner@example.test', ?, 'blockchain', ?,
			        jsonb_build_object('typed_name', ?::text, 'reason', ?::text),
			        clock_timestamp() - make_interval(secs => ?))`, id, action, target.String(), typed, reason,
			age.Seconds())
	}
	if age != 0 {
		insert(f.db)
	} else {
		testutil.WithPostgresRole(t, f.db, testutil.PostgresAdminRole, insert)
	}
	return id
}

// The database's re-bind called past the door, as the person consoleRow names.
func (f rebindFixture) rebindDirectly(tx *gorm.DB, reason string) error {
	audit := uuid.New()
	if err := tx.Exec(`
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
		VALUES (?, 'system', 'rebind-test', 'chain_signer_binding.rebind', 'blockchain', ?, '{}'::jsonb, now())`,
		audit, f.network.String()).Error; err != nil {
		return err
	}
	return tx.Exec(`SELECT public.rebind_chain_signer_binding(?, 'local', 'bip44', 195, ?, ?, 'owner@example.test', ?, ?)`,
		f.network, reboundTreasury, reboundPath, reason, audit).Error
}

// The network's name as listNetworks shows it, typed back exactly: the stored name, then its test network's own.
const (
	storedNetworkName = "reconciliation resolution test"
	startOverName     = storedNetworkName + " Nile"
)

func (f rebindFixture) rebind(t *testing.T, typed string, event uuid.UUID, halt *provisioning.TreasuryHalt) (
	ReboundTreasury, error) {
	t.Helper()
	var (
		rebound ReboundTreasury
		err     error
	)
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		rebound, err = StartNetworkOver(context.Background(), runtime, RebindRequest{
			NetworkID: f.network, TypedName: typed, Reason: rebindReason, ConsoleAuditEventID: event,
			Operator: "operator:console",
		}, halt)
	})
	return rebound, err
}

// The binding, the root, the main wallet and the custody rows, in one line.
func (f rebindFixture) state(t *testing.T) string {
	t.Helper()
	var state string
	if err := f.db.Raw(`
		SELECT (SELECT main_address || ' ' || main_derivation_path || ' ' || created_by FROM chain_signer_bindings
		         WHERE blockchain_id = ?)
		       || ' history=' || COALESCE((SELECT history_sync_status FROM wallet_meta WHERE id = ?), '-')
		       || ' main=' || COALESCE((SELECT address || '/' || derivation_path FROM wallets WHERE id = ?), '-')
		       || ' custody=' || (SELECT count(*) FROM treasury_custody WHERE blockchain_id = ?)
		       || ' revisions=' || (SELECT count(*) FROM chain_signer_binding_revisions WHERE blockchain_id = ?)`,
		f.network, f.meta, f.main, f.network, f.network).Row().Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

const unboundState = tronTreasury + " m/44'/195'/0'/0/0 application:first-start history=pending main=" +
	tronTreasury + "/m/44'/195'/0'/0/0 custody=1 revisions=0"

func requireRebindRefusal(t *testing.T, err error, code string) {
	t.Helper()
	var refusal *RebindRefusal
	if !errors.As(err, &refusal) || refusal.Code != code {
		t.Fatalf("err = %v, want the %s refusal", err, code)
	}
}

// A network bound to another seed starts over on this seed's treasury: the binding names the new address, the old
// root, its wallets and the old treasury's readings go, and what they held is kept on the revision.
func TestStartingOverMovesAHaltedNetworkToTheTreasuryItsSeedDerives(t *testing.T) {
	f := newRebindFixture(t)
	if got := f.state(t); got != unboundState {
		t.Fatalf("premise: %s", got)
	}
	event := f.consoleRow(t, rebindConsoleAction, f.network, startOverName, rebindReason, 0)
	rebound, err := f.rebind(t, startOverName, event, f.halt())
	if err != nil {
		t.Fatal(err)
	}
	want := reboundTreasury + " " + reboundPath + " owner@example.test history=pending main=" +
		reboundTreasury + "/" + reboundPath + " custody=0 revisions=1"
	if got := f.state(t); got != want {
		t.Fatalf("after starting over: %s\nwant %s", got, want)
	}
	if rebound.Revision != 1 || rebound.PreviousAddress != tronTreasury || rebound.Address != reboundTreasury ||
		rebound.Status != "pending_restart" || rebound.By != "owner@example.test" || rebound.At.Location() != time.UTC ||
		rebound.ConsoleAuditEventID != event || len(rebound.LeftBehind) != 1 ||
		rebound.LeftBehind[0].AssetID != f.asset || rebound.LeftBehind[0].Amount != "100" ||
		rebound.LeftBehind[0].Position != 7 || len(rebound.Removed) != 0 {
		t.Fatalf("started over = %+v", rebound)
	}
	var audit string
	if err := f.db.Raw(`SELECT action || ' ' || actor_id || ' ' || (metadata ->> 'console_audit_event_id') || ' ' ||
		(after_state ->> 'main_address') || ' ' || (metadata -> 'removed')::text
		FROM audit_events WHERE id = ?`, rebound.AuditEventID).Scan(&audit).Error; err != nil ||
		audit != "chain_signer_binding.start_over owner@example.test "+event.String()+" "+reboundTreasury+
			` {}` {
		t.Fatalf("audit = %q, %v", audit, err)
	}
	var at time.Time
	if err := f.db.Raw(`SELECT occurred_at FROM audit_events WHERE id = ?`, rebound.AuditEventID).Scan(&at).Error; err != nil ||
		!at.Equal(rebound.At) {
		t.Fatalf("the answer's at is %s, its audit event's %s (%v)", rebound.At, at, err)
	}
	// Once: the console's row is spent, and the binding is this seed's now.
	if _, err = f.rebind(t, startOverName, event, f.halt()); !errors.Is(err, ErrInvalidRebind) ||
		!strings.Contains(err.Error(), "already used") {
		t.Fatalf("the same console row again = %v, want it refused as used", err)
	}
	_, err = f.rebind(t, startOverName, f.consoleRow(t, rebindConsoleAction, f.network, startOverName, rebindReason, 0),
		f.halt())
	requireRebindRefusal(t, err, RebindPendingRestart)
}

// The name is the network's, typed exactly: another case, a part of it, the stored name alone or an address moves
// nothing, and the refusal names the name to type.
func TestStartingOverRefusesAnyOtherName(t *testing.T) {
	f := newRebindFixture(t)
	for _, typed := range []string{strings.ToUpper(startOverName), startOverName[:10], storedNetworkName, reboundTreasury,
		startOverName + ".", ""} {
		_, err := f.rebind(t, typed, f.consoleRow(t, rebindConsoleAction, f.network, typed, rebindReason, 0), f.halt())
		requireRebindRefusal(t, err, RebindTypedNameMismatch)
		if !strings.HasSuffix(err.Error(), ": "+startOverName) {
			t.Fatalf("typed %q: the refusal %q names no name to type", typed, err)
		}
	}
	if got := f.state(t); got != unboundState {
		t.Fatalf("refused starts changed %s", got)
	}
}

// Only a halted network starts over, and only onto what this process derives.
func TestStartingOverRefusesANetworkThatIsNotHalted(t *testing.T) {
	f := newRebindFixture(t)
	typed := startOverName
	other := f.halt()
	other.BlockchainID = uuid.New()
	for _, halt := range []*provisioning.TreasuryHalt{nil, other} {
		_, err := f.rebind(t, typed, f.consoleRow(t, rebindConsoleAction, f.network, typed, rebindReason, 0), halt)
		requireRebindRefusal(t, err, RebindNotHalted)
	}
	if got := f.state(t); got != unboundState {
		t.Fatalf("refused starts changed %s", got)
	}
}

// A reset test network starts over on the seed it has: its rows and the treasury's readings go, its binding and its
// root's derivation index stay, and its history is read again; the node losing the chain is the halt that allows it.
func TestAResetTestNetworkStartsOverOnTheSeedItHas(t *testing.T) {
	f := newRebindFixture(t)
	testutil.MustExec(t, f.db, `UPDATE wallet_meta SET last_index = 4, history_sync_status = 'completed',
		history_sync_completed_at = now() WHERE id = ?`, f.meta)
	block := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
		VALUES (?, ?, 40, ?, ?, now(), 'canonical')`, block, f.network, strings.Repeat("ab", 32),
		strings.Repeat("cd", 32))
	halt := func(reason string) {
		testutil.MustExec(t, f.db, `DELETE FROM chain_sync_checkpoints WHERE blockchain_id = ?`, f.network)
		testutil.MustExec(t, f.db, `
			INSERT INTO chain_sync_checkpoints (id, blockchain_id, stream, allowlist_revision, version, next_position,
				last_block_id, last_block_hash, observed_position, observed_hash, node_heads_observed_at,
				last_successful_scan_at, scanner_stale, scanner_lag, halted_at, halt_reason, last_error, created_at,
				updated_at)
			VALUES (gen_random_uuid(), ?, 'live:tron:canonical:v1', 1, 1, 41, ?, ?, 40, ?, now(), now(), true, 0,
			        clock_timestamp(), ?, 'the node lost the chain', now(), now())`,
			f.network, block, strings.Repeat("ab", 32), strings.Repeat("ab", 32), reason)
	}
	halt("reorg deeper than policy")
	_, err := f.rebind(t, startOverName, f.consoleRow(t, rebindConsoleAction, f.network, startOverName, rebindReason, 0), nil)
	requireRebindRefusal(t, err, RebindNotHalted)

	halt(scan.NodeHeadBelowCheckpoint)
	started, err := f.rebind(t, startOverName,
		f.consoleRow(t, rebindConsoleAction, f.network, startOverName, rebindReason, 0), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(unboundState, "custody=1", "custody=0", 1)
	if got := f.state(t); got != want {
		t.Fatalf("after starting over: %s\nwant %s", got, want)
	}
	var index int
	if err := f.db.Raw(`SELECT last_index FROM wallet_meta WHERE id = ?`, f.meta).Scan(&index).Error; err != nil || index != 4 {
		t.Fatalf("the derivation index is %d (%v), want 4: an index issued once is never issued again", index, err)
	}
	if started.Revision != 0 || started.PreviousAddress != tronTreasury || started.Address != tronTreasury ||
		started.Removed["chain_sync_checkpoints"] != 1 || started.Removed["chain_blocks"] != 1 ||
		started.Removed["treasury_custody"] != 1 || len(started.LeftBehind) != 0 {
		t.Fatalf("started over = %+v", started)
	}
}

// An unfinished payout or sweep of the network refuses, removing nothing; another network's does not.
func TestStartingOverWaitsForEveryPayoutAndSweepOfTheNetwork(t *testing.T) {
	f := newRebindFixture(t)
	payout := seedQueuedPayout(t, f.db, f.network, f.asset, 0)
	refused := func(waits, set string, values ...any) {
		t.Helper()
		testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
			testutil.MustExec(t, tx, `UPDATE withdrawals SET `+set+` WHERE id = ?`, append(values, payout)...)
		})
		_, err := f.rebind(t, startOverName, f.consoleRow(t, rebindConsoleAction, f.network, startOverName, rebindReason, 0),
			f.halt())
		t.Log(waits)
		requireRebindRefusal(t, err, RebindPayoutInFlight)
	}
	refused("a queued payout", `status = status`)
	refused("a payout waiting for approval", `status = 'needs_approval', next_attempt_at = NULL, approval_reason = 'held'`)
	refused("a gas top-up", `status = 'queued', next_attempt_at = now(), approval_reason = NULL, kind = 'gas_top_up',
		external_id = NULL, new_destination = NULL`)
	source := testutil.SeedDepositWallet(t, f.db, f.network, "sweeping-customer")
	refused("a sweep", `kind = 'sweep', max_fee_atomic = 1, (source_wallet_id, source_address) = (
		SELECT id, address FROM deposit_wallets WHERE id = ?)`, source)
	testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE withdrawals SET kind = 'payout', external_id = 'again', new_destination = false, max_fee_atomic = NULL,
			source_wallet_id = NULL, source_address = NULL WHERE id = ?`, payout)
	})
	if got := f.state(t); got != unboundState {
		t.Fatalf("a refused start changed %s", got)
	}
	var audits int64
	if err := f.db.Raw(`SELECT count(*) FROM audit_events WHERE action = ?`, rebindAuditAction).
		Row().Scan(&audits); err != nil || audits != 0 {
		t.Fatalf("a refused start left %d audit rows (%v)", audits, err)
	}
	// Failed, it no longer waits; a queued payout on another network never did.
	testutil.MustExec(t, f.db, `
		UPDATE withdrawals SET status = 'failed', completed_at = now(), next_attempt_at = NULL, failure_code = 'test_failed',
		       failure_message = 'failed for the test'
		 WHERE id = ?`, payout)
	other, otherAsset := seedTronNetwork(t, f.db)
	seedQueuedPayout(t, f.db, other, otherAsset, 0)
	if _, err := f.rebind(t, startOverName, f.consoleRow(t, rebindConsoleAction, f.network, startOverName,
		rebindReason, 0), f.halt()); err != nil {
		t.Fatalf("with only another network's payout queued: %v", err)
	}
}

func TestAPurgeRefusesANetworkThatDoesNotExist(t *testing.T) {
	f := newRebindFixture(t)
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		testutil.RequireRefusal(t, runtime.Exec(`SELECT public.purge_network_data(?, true)`, uuid.New()).Error, "55000",
			"start_over_no_network", "start over a network that does not exist")
	})
}

// A table outside the schema names a block of the network: no purge may remove it, and the start changes nothing.
func TestStartingOverRefusesWhileAnotherSchemaNamesItsRows(t *testing.T) {
	f := newRebindFixture(t)
	block := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
		VALUES (?, ?, 40, ?, ?, now(), 'canonical')`, block, f.network, strings.Repeat("ab", 32),
		strings.Repeat("cd", 32))
	testutil.MustExec(t, f.db, `CREATE SCHEMA elsewhere`)
	testutil.MustExec(t, f.db, `CREATE TABLE elsewhere.kept (block_id uuid REFERENCES public.chain_blocks (id))`)
	testutil.MustExec(t, f.db, `INSERT INTO elsewhere.kept VALUES (?)`, block)
	_, err := f.rebind(t, startOverName, f.consoleRow(t, rebindConsoleAction, f.network, startOverName, rebindReason, 0),
		f.halt())
	requireRebindRefusal(t, err, RebindRowsReferenced)
	if !strings.Contains(err.Error(), "chain_blocks") {
		t.Fatalf("the refusal %q does not name chain_blocks", err)
	}
	if got := f.state(t); got != unboundState {
		t.Fatalf("a refused start changed %s", got)
	}
}

// A writer with the runtime's password moves no treasury by itself: the database wants a person's console decision of
// this network and reason, of the last few minutes, and one decision moves the binding once.
func TestTheDatabaseRebindsOnlyOnAPersonsConsoleDecision(t *testing.T) {
	f := newRebindFixture(t)
	testutil.WithTriggersDisabled(t, f.db, "chain_signer_bindings", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE chain_signer_bindings SET activated_at = now() - interval '1 hour',
			created_at = now() - interval '1 hour'`)
	})
	rebind := func(reason string) error {
		var err error
		testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			err = runtime.Transaction(func(tx *gorm.DB) error { return f.rebindDirectly(tx, reason) })
		})
		return err
	}
	refused := func(what string, err error) {
		t.Helper()
		testutil.RequireRefusal(t, err, "42501", "rebind_needs_a_console_decision", what)
	}
	refused("no decision", rebind(rebindReason))
	f.consoleRow(t, "admin_console.withdrawals.fail", f.network, startOverName, rebindReason, 0)
	f.consoleRow(t, rebindConsoleAction, uuid.New(), startOverName, rebindReason, 0)
	refused("another action and another network", rebind(rebindReason))
	f.consoleRow(t, rebindConsoleAction, f.network, startOverName, rebindReason, 10*time.Minute)
	refused("an old decision", rebind(rebindReason))

	f.consoleRow(t, rebindConsoleAction, f.network, startOverName, rebindReason, 0)
	refused("another reason", rebind("another reason"))
	if err := rebind(rebindReason); err != nil {
		t.Fatalf("a re-bind the person decided: %v", err)
	}
	refused("the same decision again", rebind(rebindReason))
}

// An address of the old seed and a re-bind beside it never both commit: the second waits for the first, then finds it.
func TestAnAddressOfTheOldSeedAndARebindNeverBothCommit(t *testing.T) {
	var f rebindFixture
	rebind := func(tx *gorm.DB) error { return f.rebindDirectly(tx, rebindReason) }
	issue := func(tx *gorm.DB) error {
		index, err := repositories.NewSQLWalletMetaRepository(tx).IncrementLastIndex(context.Background(), f.network,
			tronTreasury)
		if err != nil {
			return err
		}
		return tx.Exec(`INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
			VALUES (gen_random_uuid(), 'TAnOldSeedsAddress', ?, ?, 'm/1')`, f.meta, index).Error
	}
	for _, test := range []struct {
		name          string
		first, second func(*gorm.DB) error
		requireNone   func(*testing.T, error)
	}{
		{"the re-bind first", rebind, issue, func(t *testing.T, err error) {
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				t.Fatalf("the old seed's address after the re-bind: %v, want no index for it", err)
			}
		}},
		{"the address first", issue, rebind, func(t *testing.T, err error) {
			testutil.RequireRefusal(t, err, "55000", "rebind_refused_customer_addresses", "the re-bind after the address")
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f = newRebindFixture(t)
			f.consoleRow(t, rebindConsoleAction, f.network, startOverName, rebindReason, 0)
			first := f.db.Begin()
			defer first.Rollback()
			if err := test.first(first); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- f.db.Transaction(test.second) }()
			deadline := time.Now().Add(10 * time.Second)
			for waiting := int64(0); waiting == 0; time.Sleep(10 * time.Millisecond) {
				if err := f.db.Raw(`SELECT count(*) FROM pg_stat_activity
					WHERE wait_event_type = 'Lock' AND datname = current_database()`).Scan(&waiting).Error; err != nil {
					t.Fatal(err)
				}
				select {
				case err := <-done:
					t.Fatalf("the second did not wait: %v", err)
				default:
				}
				if time.Now().After(deadline) {
					t.Fatal("the second never waited for the first")
				}
			}
			if err := first.Commit().Error; err != nil {
				t.Fatal(err)
			}
			test.requireNone(t, <-done)
		})
	}
}

// The start-over door purges the network first, so only a direct caller of the re-bind meets money the ledger counts:
// the old treasury's balance would stay counted where the new seed can never move it.
func TestARebindRefusesWhileTheLedgerCountsMoneyOnTheNetwork(t *testing.T) {
	f := newRebindFixture(t)
	f.consoleRow(t, rebindConsoleAction, f.network, startOverName, rebindReason, 0)
	rebind := func(tx *gorm.DB) error { return f.rebindDirectly(tx, rebindReason) }
	// Premise: with nothing counted the same call re-binds.
	premise := f.db.Begin()
	if err := rebind(premise); err != nil {
		t.Fatalf("a re-bind of a network whose ledger counts nothing: %v", err)
	}
	premise.Rollback()

	account, audit := uuid.New(), uuid.New()
	testutil.MustExec(t, f.db, `INSERT INTO ledger_accounts (id, blockchain_id, chain_asset_id, metadata)
		VALUES (?, ?, ?, '{}'::jsonb)`, account, f.network, f.asset)
	testutil.MustExec(t, f.db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
		VALUES (?, 'system', 'rebind-test', 'balance.seed', 'ledger_account', ?, '{}'::jsonb, now())`,
		audit, account.String())
	testutil.MustExec(t, f.db, `
		INSERT INTO ledger_postings (id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount, role,
			source_type, audit_event_id, created_by, effective_at, created_at)
		VALUES (?, ?, ?, ?, 'credit', 100, 'adjustment', 'operator_adjustment', ?, 'rebind-test', now(), now())`,
		uuid.New(), account, f.network, f.asset, audit)
	var err error
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		err = runtime.Transaction(rebind)
	})
	testutil.RequireRefusal(t, err, "55000", "rebind_refused_ledger_counts_money", "a re-bind while the ledger counts")
	if got := f.state(t); got != unboundState {
		t.Fatalf("a refused re-bind changed %s", got)
	}
}

// No trigger follows a wallet's address, so the re-bind itself rebuilds the main wallet's kept movements: the old
// treasury's payment out goes, the new one's payment in comes.
func TestARebindRecountsTheMainWalletsMovements(t *testing.T) {
	f := newRebindFixture(t)
	chain := recoveryFixture{db: f.db, network: f.network, native: f.asset, family: tronRecovery}
	chain.landedFrom(t, tronTreasury, paidHash, reboundTreasury, "2.5", 0, 0)
	requireMovement := func(when, want string) {
		t.Helper()
		var kept string
		if err := f.db.Raw(`SELECT COALESCE(string_agg(trim_scale(amount)::text, ' '), '-') FROM wallet_movements
			WHERE wallet_id = ?`, f.main).Scan(&kept).Error; err != nil || kept != want {
			t.Fatalf("%s the main wallet moved %s (err %v), want %s", when, kept, err, want)
		}
	}
	requireMovement("before", "-2.5")
	f.consoleRow(t, rebindConsoleAction, f.network, startOverName, rebindReason, 0)
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := f.rebindDirectly(runtime, rebindReason); err != nil {
			t.Fatal(err)
		}
	})
	requireMovement("after", "2.5")
}

// The trigger keeps the binding immutable outside the door: an update needs this transaction's revision recording it.
func TestTheTreasuryBindingChangesOnlyWithItsRevision(t *testing.T) {
	f := newRebindFixture(t)
	update := `UPDATE chain_signer_bindings SET main_address = ?, change_reason = 'hand edit', created_by = 'dba'
		WHERE blockchain_id = ?`
	testutil.RequireRefusal(t, f.db.Exec(update, reboundTreasury, f.network).Error, "55000",
		"chain signer bindings are immutable", "a hand edit")
	audit := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
		VALUES (?, 'system', 'rebind-test', 'chain_signer_binding.rebind', 'blockchain', ?, '{}'::jsonb, now())`,
		audit, f.network.String())
	revision := `
		INSERT INTO chain_signer_binding_revisions (blockchain_id, revision, previous_signer_profile,
			previous_derivation_scheme, previous_coin_type, previous_main_address, previous_main_derivation_path,
			signer_profile, derivation_scheme, coin_type, main_address, main_derivation_path, audit_event_id, created_by,
			change_reason)
		VALUES (?, ?, 'local', 'bip44', 195, ?, 'm/44''/195''/0''/0/0', 'local', 'bip44', 195, ?,
			'm/44''/195''/0''/0/0', ?, 'dba', 'hand edit')`
	// A revision from another transaction lets no later update through.
	testutil.MustExec(t, f.db, revision, f.network, 1, tronTreasury, reboundTreasury, audit)
	testutil.RequireRefusal(t, f.db.Exec(update, reboundTreasury, f.network).Error, "55000",
		"chain signer bindings are immutable", "an update after its revision's transaction")
	testutil.RequireRefusal(t, f.db.Exec(`DELETE FROM chain_signer_bindings WHERE blockchain_id = ?`,
		f.network).Error, "55000", "chain signer bindings are immutable", "a delete")
	// The same update with its revision, in one transaction, is the door's.
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(revision, f.network, 2, tronTreasury, reboundTreasury, audit).Error; err != nil {
			return err
		}
		return tx.Exec(update, reboundTreasury, f.network).Error
	}); err != nil {
		t.Fatalf("an update with its revision: %v", err)
	}
	// The runtime writes no revision itself: only through the door function.
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		testutil.RequireRefusal(t, runtime.Exec(revision, f.network, 3, reboundTreasury, tronTreasury, audit).Error,
			"42501", "permission denied", "the runtime's own revision")
	})
}
