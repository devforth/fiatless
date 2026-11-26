package ops

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/testutil"
)

const (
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
	testutil.MustExec(t, db, `INSERT INTO wallet_meta (id, main_wallet, blockchain_id) VALUES (?, ?, ?)`,
		f.meta, tronTreasury, network)
	testutil.MustExec(t, db, `
		INSERT INTO wallets (id, address, meta_id, index, derivation_path) VALUES (?, ?, ?, 0, 'm/44''/195''/0''/0/0')`,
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
			        jsonb_build_object('typed_suffix', ?::text, 'reason', ?::text),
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

func (f rebindFixture) rebind(t *testing.T, typed string, event uuid.UUID, halt *provisioning.TreasuryHalt) (
	ReboundTreasury, error) {
	t.Helper()
	var (
		rebound ReboundTreasury
		err     error
	)
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		rebound, err = RebindTreasury(context.Background(), runtime, RebindRequest{
			NetworkID: f.network, TypedSuffix: typed, Reason: rebindReason, ConsoleAuditEventID: event,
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
		       || ' meta=' || (SELECT main_wallet || '/' || history_sync_status FROM wallet_meta WHERE id = ?)
		       || ' main=' || (SELECT address || '/' || derivation_path FROM wallets WHERE id = ?)
		       || ' custody=' || (SELECT count(*) FROM treasury_custody WHERE blockchain_id = ?)
		       || ' revisions=' || (SELECT count(*) FROM chain_signer_binding_revisions WHERE blockchain_id = ?)`,
		f.network, f.meta, f.main, f.network, f.network).Row().Scan(&state); err != nil {
		t.Fatal(err)
	}
	return state
}

const unboundState = tronTreasury + " m/44'/195'/0'/0/0 application:first-start meta=" + tronTreasury +
	"/pending main=" + tronTreasury + "/m/44'/195'/0'/0/0 custody=1 revisions=0"

func requireRebindRefusal(t *testing.T, err error, code string) {
	t.Helper()
	var refusal *RebindRefusal
	if !errors.As(err, &refusal) || refusal.Code != code {
		t.Fatalf("err = %v, want the %s refusal", err, code)
	}
}

// A network bound to another seed moves to this seed's treasury: the binding, the root and its main wallet name the
// new address, the old treasury's readings go and what they held is kept on the revision.
func TestTheRebindDoorMovesAHaltedNetworkToTheTreasuryItsSeedDerives(t *testing.T) {
	f := newRebindFixture(t)
	if got := f.state(t); got != unboundState {
		t.Fatalf("premise: %s", got)
	}
	typed := RebindSuffix(reboundTreasury)
	event := f.consoleRow(t, rebindConsoleAction, f.network, typed, rebindReason, 0)
	rebound, err := f.rebind(t, typed, event, f.halt())
	if err != nil {
		t.Fatal(err)
	}
	want := reboundTreasury + " " + reboundPath + " owner@example.test meta=" + reboundTreasury + "/pending main=" +
		reboundTreasury + "/" + reboundPath + " custody=0 revisions=1"
	if got := f.state(t); got != want {
		t.Fatalf("after the re-bind: %s\nwant %s", got, want)
	}
	if rebound.Revision != 1 || rebound.PreviousAddress != tronTreasury || rebound.Address != reboundTreasury ||
		rebound.Status != "pending_restart" || rebound.ReboundBy != "owner@example.test" ||
		rebound.ConsoleAuditEventID != event || len(rebound.LeftBehind) != 1 ||
		rebound.LeftBehind[0].ChainAssetID != f.asset || rebound.LeftBehind[0].Amount != "100" ||
		rebound.LeftBehind[0].Position != 7 {
		t.Fatalf("rebound = %+v", rebound)
	}
	var audit string
	if err := f.db.Raw(`SELECT action || ' ' || actor_id || ' ' || (metadata ->> 'console_audit_event_id') || ' ' ||
		(after_state ->> 'main_address') FROM audit_events WHERE id = ?`, rebound.AuditEventID).Scan(&audit).Error; err != nil ||
		audit != "chain_signer_binding.rebind owner@example.test "+event.String()+" "+reboundTreasury {
		t.Fatalf("audit = %q, %v", audit, err)
	}
	// Once: the console's row is spent, and the binding is this seed's now.
	if _, err = f.rebind(t, typed, event, f.halt()); !errors.Is(err, ErrInvalidRebind) ||
		!strings.Contains(err.Error(), "already used") {
		t.Fatalf("the same console row again = %v, want it refused as used", err)
	}
	_, err = f.rebind(t, typed, f.consoleRow(t, rebindConsoleAction, f.network, typed, rebindReason, 0), f.halt())
	requireRebindRefusal(t, err, RebindPendingRestart)
}

// The suffix is the new address's, typed exactly: the bound one's, a case change or a prefix moves nothing.
func TestTheRebindDoorRefusesAnyOtherSuffix(t *testing.T) {
	f := newRebindFixture(t)
	suffix := RebindSuffix(reboundTreasury)
	for _, typed := range []string{RebindSuffix(tronTreasury), strings.ToUpper(suffix), reboundTreasury[:6],
		suffix[1:], ""} {
		_, err := f.rebind(t, typed, f.consoleRow(t, rebindConsoleAction, f.network, typed, rebindReason, 0), f.halt())
		requireRebindRefusal(t, err, RebindTypedSuffixMismatch)
	}
	if got := f.state(t); got != unboundState {
		t.Fatalf("refused re-binds changed %s", got)
	}
}

// Only a halted network moves, and only to what this process derives.
func TestTheRebindDoorRefusesANetworkThatIsNotHalted(t *testing.T) {
	f := newRebindFixture(t)
	typed := RebindSuffix(reboundTreasury)
	other := f.halt()
	other.BlockchainID = uuid.New()
	for _, halt := range []*provisioning.TreasuryHalt{nil, other} {
		_, err := f.rebind(t, typed, f.consoleRow(t, rebindConsoleAction, f.network, typed, rebindReason, 0), halt)
		requireRebindRefusal(t, err, RebindNotHalted)
	}
	if got := f.state(t); got != unboundState {
		t.Fatalf("refused re-binds changed %s", got)
	}
}

// What the old seed would strand refuses the door in the database, whoever calls it.
func TestTheRebindDoorRefusesWhatTheOldSeedWouldStrand(t *testing.T) {
	for name, tc := range map[string]struct {
		seed func(t *testing.T, f rebindFixture)
		code string
	}{
		"a customer address": {code: RebindCustomerAddresses, seed: func(t *testing.T, f rebindFixture) {
			testutil.MustExec(t, f.db, `
				INSERT INTO wallets (id, address, meta_id, index, derivation_path)
				VALUES (?, 'TPL66VK2gCXNCD7EJg9pgJRfqcRazjhUZY', ?, 1, 'm/44''/195''/0''/0/1')`, uuid.New(), f.meta)
		}},
		"money the ledger counts": {code: RebindLedgerCountsMoney, seed: func(t *testing.T, f rebindFixture) {
			account, audit := uuid.New(), uuid.New()
			testutil.MustExec(t, f.db, `
				INSERT INTO project_asset_accounts (id, blockchain_id, chain_asset_id, status, metadata)
				VALUES (?, ?, ?, 'active', '{}'::jsonb)`, account, f.network, f.asset)
			testutil.MustExec(t, f.db, `
				INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
				VALUES (?, 'system', 'rebind-test', 'balance.seed', 'project_asset_account', ?, '{}'::jsonb, now())`,
				audit, account.String())
			testutil.MustExec(t, f.db, `
				INSERT INTO project_asset_postings (
					id, project_asset_account_id, blockchain_id, chain_asset_id, direction, amount, raw_amount, role,
					source_type, audit_event_id, created_by, effective_at, created_at
				) VALUES (?, ?, ?, ?, 'credit', 100, '100', 'adjustment', 'operator_adjustment', ?, 'rebind-test',
				          now(), now())`, uuid.New(), account, f.network, f.asset, audit)
		}},
		"an unfinished payout": {code: RebindPayoutInFlight, seed: func(t *testing.T, f rebindFixture) {
			seedQueuedPayout(t, f.db, f.network, f.asset, 0)
		}},
		"the old treasury's walk": {code: RebindHistoryRunning, seed: func(t *testing.T, f rebindFixture) {
			job := uuid.New()
			if err := f.db.Transaction(func(tx *gorm.DB) error {
				if err := tx.Exec(`
					INSERT INTO history_backfill_jobs (
						id, wallet_id, blockchain_id, job_protocol, deposit_wallet_id, provider, stream, generation,
						frozen_upper_boundary, boundary_captured_at, opaque_cursor, allowlist_revision, status,
						attempt_count, delivery_count, max_attempts, created_at, updated_at
					) VALUES (?, ?, ?, 1, NULL, 'tronscan', 'tron_transactions', 1, '{"position": 1}'::jsonb, now(),
						'{}'::jsonb, 1, 'pending', 0, 0, 4, now(), now())`, job, f.main, f.network).Error; err != nil {
					return err
				}
				return tx.Exec(`
					INSERT INTO history_backfill_job_assets (
						history_backfill_job_id, deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision
					) VALUES (?, NULL, ?, ?, 1)`, job, f.network, f.asset).Error
			}); err != nil {
				t.Fatalf("seed the old treasury's walk: %v", err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRebindFixture(t)
			tc.seed(t, f)
			typed := RebindSuffix(reboundTreasury)
			_, err := f.rebind(t, typed, f.consoleRow(t, rebindConsoleAction, f.network, typed, rebindReason, 0), f.halt())
			requireRebindRefusal(t, err, tc.code)
			if got := f.state(t); got != unboundState {
				t.Fatalf("a refused re-bind changed %s", got)
			}
			var audits int64
			if err := f.db.Raw(`SELECT count(*) FROM audit_events WHERE action = ?`, rebindAuditAction).
				Row().Scan(&audits); err != nil || audits != 0 {
				t.Fatalf("a refused re-bind left %d audit rows (%v)", audits, err)
			}
		})
	}
}

// The person comes from the console's own row, which must record this very decision, recently, and only once.
func TestTheRebindDoorTakesThePersonFromTheConsoleAuditRow(t *testing.T) {
	f := newRebindFixture(t)
	typed := RebindSuffix(reboundTreasury)
	for name, tc := range map[string]struct {
		event uuid.UUID
		want  string
	}{
		"another action":  {f.consoleRow(t, "admin_console.withdrawals.fail", f.network, typed, rebindReason, 0), "is not a console decision"},
		"another network": {f.consoleRow(t, rebindConsoleAction, uuid.New(), typed, rebindReason, 0), "records another decision"},
		"another suffix":  {f.consoleRow(t, rebindConsoleAction, f.network, "zzzzzz", rebindReason, 0), "records another decision"},
		"another reason":  {f.consoleRow(t, rebindConsoleAction, f.network, typed, "another reason", 0), "records another decision"},
		"an earlier time": {f.consoleRow(t, rebindConsoleAction, f.network, typed, rebindReason, 10*time.Minute), "not from the last few minutes"},
		"no such event":   {uuid.New(), "does not exist"},
	} {
		_, err := f.rebind(t, typed, tc.event, f.halt())
		if !errors.Is(err, ErrInvalidRebind) || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
	if got := f.state(t); got != unboundState {
		t.Fatalf("refused re-binds changed %s", got)
	}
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
	testutil.RequireRefusal(t, f.db.Exec(revision, f.network, 3, tronTreasury, reboundTreasury, audit).Error, "55000",
		"rebind_revision_follows_the_binding", "a revision that skips one")
	testutil.RequireRefusal(t, f.db.Exec(revision, f.network, 2, reboundTreasury, tronTreasury, audit).Error, "55000",
		"rebind_revision_follows_the_binding", "a revision from another binding")
	for _, edit := range []string{
		`UPDATE chain_signer_binding_revisions SET change_reason = 'rewritten' WHERE blockchain_id = ?`,
		`DELETE FROM chain_signer_binding_revisions WHERE blockchain_id = ?`,
	} {
		testutil.RequireRefusal(t, f.db.Exec(edit, f.network).Error, "55000", "append-only", edit)
	}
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
