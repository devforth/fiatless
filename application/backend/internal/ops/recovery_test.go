package ops

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/withdrawalreaper"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

const (
	recoveryTreasury    = "TLa2f6VPqDgRE67v1736s7bJ8Ray5wYjU7"
	recoveryDestination = "TQ5NMqJjhpQGK7YJbESKtNCo86PJ89ujio"
)

// The network a recovery fixture runs: Tron, or an EVM network.
type recoveryFamily struct {
	namespace, prefix, treasury, destination, profile string
	coinType, decimals                                int
}

var (
	tronRecovery = recoveryFamily{namespace: "tron", prefix: "tron", treasury: recoveryTreasury,
		destination: recoveryDestination, profile: "tron-local", coinType: 195, decimals: 6}
	evmRecovery = recoveryFamily{namespace: "eip155", prefix: "evm",
		treasury: "0xdb3D8F08b815FA39900935C33A337Ac6BfbbcAbA", destination: "0x2D23690a2960674D90E421DC123ed6FF022d5102",
		profile: "ethereum-env", coinType: 60, decimals: 18}
)

// A network as the restored database holds it: a funded ledger, a healthy scanner, a treasury and a queued payout
// of 2.5 of the native coin.
type recoveryFixture struct {
	db       *gorm.DB
	family   recoveryFamily
	network  uuid.UUID
	native   uuid.UUID
	payout   uuid.UUID
	lane     *outbound.Store
	position int64
}

func newRecoveryFixture(t *testing.T) *recoveryFixture {
	t.Helper()
	return newRecoveryFixtureOn(t, tronRecovery)
}

func newRecoveryFixtureOn(t *testing.T, family recoveryFamily) *recoveryFixture {
	t.Helper()
	db := testutilDB(t)
	var network, native uuid.UUID
	if family.namespace == "tron" {
		network, native = seedTronNetwork(t, db)
	} else {
		network, native = seedEVMRecoveryNetwork(t, db, "recovery test", "11155111")
	}
	path := fmt.Sprintf("m/44'/%d'/0'/0/0", family.coinType)
	testutil.MustExec(t, db, `
		INSERT INTO chain_signer_bindings (
			blockchain_id, signer_profile, derivation_scheme, coin_type, main_address, main_derivation_path,
			activated_at, created_by, change_reason, created_at
		) VALUES (?, ?, 'bip44', ?, ?, ?, now(), 'recovery-test', 'test', now())`,
		network, family.profile, family.coinType, family.treasury, path)
	metaID := uuid.New()
	testutil.MustExec(t, db, `INSERT INTO wallet_meta (id, blockchain_id, last_index) VALUES (?, ?, 3)`, metaID, network)
	testutil.MustExec(t, db, `INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path) VALUES (?, ?, ?, 0, ?)`,
		uuid.New(), family.treasury, metaID, path)
	account, audit := uuid.New(), uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO ledger_accounts (id, blockchain_id, chain_asset_id, metadata)
		VALUES (?, ?, ?, '{"recovery_test":true}'::jsonb)`, account, network, native)
	testutil.MustExec(t, db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at, created_at)
		VALUES (?, 'system', 'recovery-test', 'balance.seed', 'ledger_account', ?, '{}'::jsonb, now(), now())`,
		audit, account.String())
	testutil.MustExec(t, db, `
		INSERT INTO ledger_postings (
			id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount, role,
			source_type, audit_event_id, created_by, effective_at, created_at
		) VALUES (?, ?, ?, ?, 'credit', 100, 'adjustment', 'operator_adjustment', ?, 'recovery-test', now(), now())`,
		uuid.New(), account, network, native, audit)
	block := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
		VALUES (?, ?, 1, 'recovery-block-1', 'recovery-block-0', now(), 'canonical')`, block, network)
	testutil.MustExec(t, db, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, next_position, last_block_id, last_block_hash, allowlist_revision, version,
			observed_position, observed_hash, node_heads_observed_at, last_successful_scan_at, scanner_stale,
			scanner_lag
		) VALUES (?, ?, ?, 2, ?, 'recovery-block-1', 1, 1, 1, 'recovery-block-1', now(),
		          now(), false, 0)`, uuid.New(), network, "live:"+family.prefix+":canonical:v1", block)
	payout := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, amount, destination_type,
			destination_address, fee_policy, status, requested_by, external_id
		) VALUES (?, ?, ?, 2.5, 'address', ?, 'normal', 'queued', 'recovery-test', gen_random_uuid()::text)`,
		payout, network, native, family.destination)
	lane, err := outbound.NewStore(db, outbound.Lane{
		Name: "tron", Namespace: "tron", Protocol: "tron",
	})
	if err != nil {
		t.Fatal(err)
	}
	return &recoveryFixture{db: db, family: family, network: network, native: native, payout: payout, lane: lane,
		position: 1}
}

// A provisioned EVM network of that name and chain ID; returns it and its native asset.
func seedEVMRecoveryNetwork(t *testing.T, db *gorm.DB, name, reference string) (uuid.UUID, uuid.UUID) {
	t.Helper()
	coinID, chainID, network := uuid.New(), uuid.New(), uuid.New()
	suffix := network.String()[:8]
	testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Ether', 'ETH')`,
		coinID, "eth-"+suffix)
	testutil.MustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active) VALUES (?, ?, 'Ethereum', 'ETH', ?, true)`,
		chainID, "eip155-"+suffix, coinID)
	testutil.MustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network) VALUES (?, ?, ?, 'ETH', 'testnet')`,
		network, chainID, name)
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: network, Namespace: "eip155", Reference: reference, NativeDecimals: 18,
		RequiredConfirmations: 1, ProvisioningReason: "recovery test", VerificationSource: "test",
	}}, "recovery-test"); err != nil {
		t.Fatalf("provision the network: %v", err)
	}
	return network, provisioning.DeriveCanonicalAssetID(network, "native")
}

// What the old database sent after the point: the treasury paid amount to destination for a fee of feeAtomic.
func (f *recoveryFixture) landed(t *testing.T, txHash, destination, amount string, feeAtomic int64, age time.Duration) uuid.UUID {
	t.Helper()
	return f.landedFrom(t, f.family.treasury, txHash, destination, amount, feeAtomic, age)
}

func (f *recoveryFixture) landedFrom(
	t *testing.T, sender, txHash, destination, amount string, feeAtomic int64, age time.Duration,
) uuid.UUID {
	t.Helper()
	f.position++
	block, blockHash := uuid.New(), "recovery-block-"+txHash
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
		VALUES (?, ?, ?, ?, 'recovery-parent', now(), 'canonical')`, block, f.network, f.position, blockHash)
	var policy uuid.UUID
	var version, required int64
	if err := f.db.Raw(`
		SELECT head.policy_id, policy.version, policy.required_confirmation_count
		  FROM confirmation_policy_heads AS head JOIN confirmation_policies AS policy ON policy.id = head.policy_id
		 WHERE head.blockchain_id = ?`, f.network).Row().Scan(&policy, &version, &required); err != nil {
		t.Fatal(err)
	}
	transaction := uuid.New()
	fee := decimal.NewFromInt(feeAtomic).Shift(-int32(f.family.decimals)).String()
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state, succeeded,
			sender_address, recipient_address, fee, raw_fee, effective_policy_id, effective_policy_version, required_confirmation_count, current_confirmation_count, remaining_confirmation_count,
			progress_percent, confirmed_at, confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, 'confirmed', true, ?, ?, ?::numeric, ?, ?, ?, ?, ?, 0, 100,
		          now(), now(), false, now() - make_interval(secs => ?), now())`,
		transaction, f.network, txHash, block, f.position, blockHash, sender, destination, fee,
		strconv.FormatInt(feeAtomic, 10), policy, version, required, required, age.Seconds())
	prefix := f.family.prefix
	f.event(t, transaction, block, blockHash, prefix+":"+txHash+":native:root", prefix+"_native_transfer",
		map[string]string{"from:" + sender: "-" + amount, "to:" + destination: amount}, "balance_delta")
	// As the decoder writes it: a free transfer (Tron's staked bandwidth) has no fee event.
	if feeAtomic > 0 {
		f.event(t, transaction, block, blockHash, prefix+":"+txHash+":fee", prefix+"_transaction_fee",
			map[string]string{"payer:" + sender: "-" + fee}, "fee")
	}
	return transaction
}

func (f *recoveryFixture) event(
	t *testing.T, transaction, block uuid.UUID, blockHash, key, kind string, effects map[string]string, effectKind string,
) {
	t.Helper()
	event := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id, event_key, tx_id, event_kind,
			source, status, finality, allowlist_revision, event_time, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'node', 'canonical', 'finalized', 1, now(), now(), now())`,
		event, f.network, block, f.position, blockHash, transaction, key, key, kind)
	index := 0
	for effectKey, amount := range effects {
		address := effectKey[strings.IndexByte(effectKey, ':')+1:]
		if f.family.namespace == "eip155" {
			address = strings.ToLower(address) // as the decoder writes it
		}
		testutil.MustExec(t, f.db, `
			INSERT INTO chain_effects (id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address,
			                           amount, raw_amount, kind)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?::numeric, trim_scale(?::numeric * power(10::numeric, ?))::text, ?)`,
			uuid.New(), f.network, event, effectKey, index, f.native, address, amount, amount, f.family.decimals,
			effectKind)
		index++
	}
}

// A restore as the api sees it: the database recorded another cluster than the one serving it now.
func (f *recoveryFixture) restore(t *testing.T) {
	t.Helper()
	testutil.MustExec(t, f.db, `
		INSERT INTO database_identities (system_identifier, timeline)
		SELECT system_identifier, timeline + 1 FROM public.database_identity_now()
		ON CONFLICT (singleton) DO UPDATE SET timeline = EXCLUDED.timeline`)
}

// Every scanner, healthy, has read a block made after the open recovery's first minutes.
func (f *recoveryFixture) scanned(t *testing.T) {
	t.Helper()
	f.scannedThrough(t, "5 minutes 1 second")
}

// Every scanner, healthy, has read a block made this long after the open recovery opened; where sends expire by height,
// as many such blocks as recoveryExpiryBlocks counts.
func (f *recoveryFixture) scannedThrough(t *testing.T, after string) {
	t.Helper()
	testutil.RecoveryPastItsMargin(t, f.db)
	for namespace, blocks := range recoveryExpiryBlocks {
		var tips []struct {
			BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
			Stream       string    `gorm:"column:stream"`
			Position     int64     `gorm:"column:position"`
		}
		if err := f.db.Raw(`
			SELECT checkpoint.blockchain_id, checkpoint.stream,
			       (SELECT max(block.position) FROM chain_blocks AS block
			         WHERE block.blockchain_id = checkpoint.blockchain_id) AS position
			  FROM chain_sync_checkpoints AS checkpoint
			  JOIN chain_runtime_identities AS runtime
			    ON runtime.blockchain_id = checkpoint.blockchain_id AND runtime.namespace = ?
			 WHERE checkpoint.stream ~ '^live:[a-z0-9-]+:canonical:v1$' AND checkpoint.last_block_id IS NOT NULL`,
			namespace).Scan(&tips).Error; err != nil {
			t.Fatal(err)
		}
		for _, tip := range tips {
			testutil.MustExec(t, f.db, `
				INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
				SELECT gen_random_uuid(), ?, ?::bigint + step, '0x' || lpad(to_hex(?::bigint + step), 64, '0'),
				       '0x' || lpad(to_hex(?::bigint + step - 1), 64, '0'),
				       (SELECT opened_at FROM recovery_holds WHERE accepted_at IS NULL) + ?::interval, 'canonical' FROM generate_series(1, ?) AS step`,
				tip.BlockchainID, tip.Position, tip.Position, tip.Position, after, blocks)
			testutil.MoveCheckpoint(t, f.db, tip.BlockchainID, tip.Stream, tip.Position+int64(blocks))
		}
	}
	testutil.MustExec(t, f.db, `
		UPDATE chain_blocks SET block_time = (SELECT opened_at FROM recovery_holds WHERE accepted_at IS NULL)
		                                     + ?::interval
		 WHERE id IN (SELECT last_block_id FROM chain_sync_checkpoints)`, after)
	testutil.MustExec(t, f.db, `
		UPDATE chain_sync_checkpoints SET last_successful_scan_at = clock_timestamp(),
		       node_heads_observed_at = clock_timestamp()`)
}

// recovery-begin after a restore to a minute ago.
func (f *recoveryFixture) begin(t *testing.T) RecoveryHold {
	t.Helper()
	begun, err := asRuntime(t, f.db, func(runtime *gorm.DB) (BegunRecovery, error) {
		return BeginRecovery(context.Background(), runtime, BeginRecoveryRequest{
			RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"})
	})
	if err != nil {
		t.Fatal(err)
	}
	return begun.Hold
}

func (f *recoveryFixture) accept(t *testing.T, request ...AcceptRecoveryRequest) (AcceptedRecovery, error) {
	t.Helper()
	asked := AcceptRecoveryRequest{}
	if len(request) > 0 {
		asked = request[0]
	}
	asked.Operator, asked.Reason = "alice", "read recovery-status"
	return asRuntime(t, f.db, func(runtime *gorm.DB) (AcceptedRecovery, error) {
		return AcceptRecovery(context.Background(), runtime, asked)
	})
}

func (f *recoveryFixture) status(t *testing.T) string {
	t.Helper()
	out, err := cliAs(t, f.db, "recovery-status")
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// The accept as recovery-status prints it, a person's words in place of <...>.
func (f *recoveryFixture) printedAccept(t *testing.T, highestNonce string) []string {
	t.Helper()
	status := f.status(t)
	_, command, printed := strings.Cut(status, ": recovery-accept ")
	if !printed {
		t.Fatalf("recovery-status prints no accept:\n%s", status)
	}
	command, _, _ = strings.Cut(command, "\n")
	command = strings.NewReplacer("<you>", "alice", `"<what you checked>"`, "checked").Replace(command)
	command = regexp.MustCompile(`<highest[^>]*>`).ReplaceAllString(command, highestNonce)
	return append([]string{"recovery-accept"}, strings.Fields(command)...)
}

func requireSaid(t *testing.T, said string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(said, want) {
			t.Errorf("no %q in:\n%s", want, said)
		}
	}
}

func (f *recoveryFixture) approve(t *testing.T, payout uuid.UUID) error {
	t.Helper()
	_, err := decideAsRuntime(t, f.db, PayoutDecisionRequest{WithdrawalID: payout, Approve: true,
		Reason: approvalDecisionReason, Operator: "operator:console", ConsoleAuditEventID: approvalConsoleRow(t, f.db,
			approvePayoutConsoleAction, payout.String(), map[string]any{"reason": approvalDecisionReason}, 0)})
	return err
}

func (f *recoveryFixture) claim(t *testing.T) (outbound.Lease, error) {
	t.Helper()
	return f.lane.Claim(context.Background(), "recovery-test-lane", []uuid.UUID{f.network}, time.Minute,
		outbound.ClaimOptions{}, func(*gorm.DB, outbound.Lease) error { return nil })
}

func (f *recoveryFixture) scalar(t *testing.T, query string, args ...any) string {
	t.Helper()
	var value string
	if err := f.db.Raw(query, args...).Row().Scan(&value); err != nil {
		t.Fatalf("%s: %v", strings.Fields(query)[0], err)
	}
	return value
}

func asRuntime[T any](t *testing.T, db *gorm.DB, door func(*gorm.DB) (T, error)) (T, error) {
	t.Helper()
	var (
		result T
		err    error
	)
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		result, err = door(runtime)
	})
	return result, err
}

func requireRecoveryRefusal(t *testing.T, err error, code string) *RecoveryRefusal {
	t.Helper()
	var refusal *RecoveryRefusal
	if !errors.As(err, &refusal) || refusal.Code != code {
		t.Fatalf("door = %v, want the %s refusal", err, code)
	}
	return refusal
}

const (
	paidHash  = "aa11000000000000000000000000000000000000000000000000000000000001"
	otherHash = "bb22000000000000000000000000000000000000000000000000000000000002"
)

// Before: a restored database queued a payout its old self had already paid, and the lane paid it again. A restore holds
// every claim; the accept records the transfer and sends the payout to approval, where the transfer still holds it.
func TestARestoredPayoutTheChainShowsPaidWaitsForItsMerchantAndIsNeverSentAgain(t *testing.T) {
	f := newRecoveryFixture(t)
	transfer := f.landed(t, paidHash, recoveryDestination, "2.5", 1100000, 0)
	f.restore(t)

	// The reproduction: the restored payout must not be claimed, before the api even restarts.
	if lease, err := f.claim(t); !errors.Is(err, outbound.ErrNoWork) {
		t.Fatalf("the lane claimed restored payout %s while the database is not the one it recorded: %v",
			lease.WithdrawalID, err)
	}
	hold, err := asRuntime(t, f.db, func(runtime *gorm.DB) (*RecoveryHold, error) {
		return GuardDatabaseIdentity(context.Background(), runtime)
	})
	if err != nil || hold == nil || hold.Cause != RecoveryCauseIdentityChanged || hold.OpenedBy != "fiatless:startup" {
		t.Fatalf("the startup guard opened %+v (%v), want a hold for the changed database", hold, err)
	}
	if _, err := f.claim(t); !errors.Is(err, outbound.ErrNoWork) {
		t.Fatalf("the lane claimed the restored payout while the recovery is open: %v", err)
	}
	// The fence behind the gate: a claim that skips it is refused by name.
	requireHeldClaim(t, f.db.Exec(`
		UPDATE withdrawals SET status = 'signing', next_attempt_at = NULL, lease_owner = 'a-lane',
		       lease_acquired_at = clock_timestamp(), lease_expires_at = clock_timestamp() + interval '1 minute',
		       lease_fencing_token = lease_fencing_token + 1, attempt_count = attempt_count + 1,
		       last_attempt_at = clock_timestamp()
		 WHERE id = ?`, f.payout).Error, "withdrawals")

	const early = "has not yet read the blocks of the first 5 minutes after the recovery opened"
	status := f.status(t)
	requireSaid(t, status, paidHash, "moved -3.6 trx", "Payouts recovery-accept sends to approval:\n  "+
		"reconciliation resolution test  "+f.payout.String()+"  queued  2.5 trx", early,
		"if this database was restored after that time, run recovery-begin")
	if strings.Contains(status, "recovery-accept -operator") {
		t.Fatalf("recovery-status prints an accept that is refused:\n%s", status)
	}
	_, err = f.accept(t)
	requireSaid(t, requireRecoveryRefusal(t, err, RecoveryNotSettled).Message, early)

	f.scanned(t)
	requireSaid(t, f.status(t), "nothing holds it: recovery-accept")
	before := f.ledger(t)
	accepted, err := f.accept(t)
	if err != nil || accepted.Hold.ID != hold.ID {
		t.Fatalf("accept = %+v, %v", accepted, err)
	}
	if got := f.scalar(t, `
		SELECT public.recovery_hold_open() || ' ' || w.status || ' ' || w.approval_reason || ' ' ||
		       (SELECT string_agg(e.event_type || ':' || COALESCE(e.payload ->> 'approval_reason', '-'), ','
		                          ORDER BY e.occurred_at)
		          FROM outbox_events AS e WHERE e.aggregate_id = w.id::text) || ' ' ||
		       (SELECT string_agg(incident.kind || ' ' || trim_scale(incident.amount) || ' seen by ' ||
		                          COALESCE(incident.acknowledged_by || ': ' || incident.acknowledgement_reason, '-'), ',')
		          FROM treasury_incidents AS incident WHERE incident.chain_transaction_id = ?)
		  FROM withdrawals AS w WHERE w.id = ?`, transfer, f.payout); got != "false needs_approval "+
		restoredPayoutReason+" payout.queued:-,payout.needs_approval:"+restoredPayoutReason+
		" outside_outflow -3.6 seen by cli:alice: read recovery-status" {
		t.Fatalf("after the accept: %s", got)
	}
	if got := f.scalar(t, `SELECT string_agg(action || ' ' || actor_id, ',' ORDER BY action) FROM audit_events
		WHERE metadata ->> 'recovery_id' = ?`, hold.ID); got != "deposit_index.raise cli:alice,"+
		"treasury.recovery_outflow_recorded cli:alice,withdrawal.sent_to_approval cli:alice" {
		t.Fatalf("the accept audited %s", got)
	}
	// Approved in haste it still waits: the transfer pays it exactly.
	if err := f.approve(t, f.payout); err != nil {
		t.Fatal(err)
	}
	if lease, err := f.claim(t); !errors.Is(err, outbound.ErrNoWork) {
		t.Fatalf("the lane claimed %s: the restored payout would be paid twice", lease.WithdrawalID)
	}
	if paid, err := paidByAsRuntime(t, f.db, f.payout, paidHash); err != nil || paid.Status != "confirmed" {
		t.Fatalf("end it on the transfer: %+v, %v", paid, err)
	}
	if after := f.ledger(t); before != "100" || after != "96.4" {
		t.Fatalf("the ledger went from %s to %s, want what the one transfer took", before, after)
	}
}

func requireHeldClaim(t *testing.T, err error, table string) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "55000" ||
		!strings.Contains(pgErr.Message, table+" ") ||
		!strings.Contains(pgErr.Message, "waits while a point-in-time recovery is open") {
		t.Fatalf("the %s claim = %v, want the recovery hold's refusal", table, err)
	}
}

// The hazard the hold answers, as every restore looked before it: the lane cannot see that the chain already paid
// a payout the restored database queued, and claims it to send again.
func TestWithoutARecoveryTheLaneClaimsAPayoutTheChainAlreadyPaid(t *testing.T) {
	f := newRecoveryFixture(t)
	f.landed(t, paidHash, recoveryDestination, "2.5", 1100000, 0)
	lease, err := f.claim(t)
	if err != nil || lease.WithdrawalID != f.payout {
		t.Fatalf("claim = %+v, %v: the lane no longer claims a restored payout by itself; revisit the recovery "+
			"hold's reason to exist", lease, err)
	}
}

func TestTheStartupGuardRecordsTheClusterAndOpensARecoveryEachTimeItChanges(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	guard := func() *RecoveryHold {
		t.Helper()
		hold, err := asRuntime(t, f.db, func(runtime *gorm.DB) (*RecoveryHold, error) {
			return GuardDatabaseIdentity(ctx, runtime)
		})
		if err != nil {
			t.Fatalf("guard: %v", err)
		}
		return hold
	}
	if hold := guard(); hold != nil {
		t.Fatalf("a first start opened %+v", hold)
	}
	if got := f.scalar(t, `
		SELECT ((recorded.system_identifier, recorded.timeline) =
		        (current_identity.system_identifier, current_identity.timeline))::text
		  FROM database_identities AS recorded
		 CROSS JOIN public.database_identity_now() AS current_identity`); got != "true" {
		t.Fatalf("the first start recorded another cluster: %s", got)
	}
	if hold := guard(); hold != nil {
		t.Fatalf("a restart on the same cluster opened %+v", hold)
	}
	testutil.MustExec(t, f.db, `UPDATE database_identities SET recorded_at = now() - interval '2 hours'`)
	recordedAt := f.scalar(t, `SELECT recorded_at::text FROM database_identities`)
	f.restore(t)
	opened := guard()
	if opened == nil || opened.Cause != RecoveryCauseIdentityChanged ||
		!strings.Contains(opened.OpenReason, "a restore or a failover") {
		t.Fatalf("a start on a changed cluster opened %+v", opened)
	}
	// Reaches back to the start that recorded the old cluster, a restored row: at or before the recovery point.
	if got := f.scalar(t, `SELECT restored_through::text FROM recovery_holds WHERE id = ?`, opened.ID); got != recordedAt {
		t.Fatalf("the hold reaches back to %s, want the recorded start %s", got, recordedAt)
	}
	if again := guard(); again == nil || again.ID != opened.ID {
		t.Fatalf("a restart during the recovery returned %+v, want the open hold", again)
	}
	// A second restore has a recovery of its own, back to the earlier point; the first one closes.
	f.restore(t)
	second := guard()
	if second == nil || second.ID == opened.ID || !second.RestoredThrough.Equal(opened.RestoredThrough) ||
		!strings.Contains(second.OpenReason, opened.ID.String()) {
		t.Fatalf("a second change during the recovery opened %+v, want a new hold that names %s", second, opened.ID)
	}
	if got := f.scalar(t, `SELECT count(*) || ' holds, open: ' || string_agg(id::text, ',') FILTER (WHERE accepted_at IS NULL)
		FROM recovery_holds`); got != "2 holds, open: "+second.ID.String() {
		t.Fatalf("after the second change: %s", got)
	}
	if got := f.scalar(t, `SELECT string_agg(action || ' ' || target_id, ', ' ORDER BY occurred_at) FROM audit_events
		WHERE actor_type = 'system' AND actor_id = 'fiatless:startup'`); got != "recovery.opened "+opened.ID.String()+
		", recovery.superseded "+opened.ID.String()+", recovery.opened "+second.ID.String() {
		t.Fatalf("the audit rows are %s", got)
	}
}

// Before: a restore brought back the old process's failure streaks, so /readyz answered degraded at the start for
// lanes that ran clean here. Now opening a recovery, at the startup guard or by recovery-begin, clears the streaks and
// its audit row counts them; the failures themselves stay on record.
func TestOpeningARecoveryClearsTheRestoredLanesFailureStreaks(t *testing.T) {
	for _, opener := range []string{"the startup guard", "recovery-begin"} {
		t.Run(opener, func(t *testing.T) {
			f := newRecoveryFixture(t)
			ctx := context.Background()
			testutil.MustExec(t, f.db, `
				INSERT INTO task_health (
					task_name, state, cycle_delay_seconds, timeout_seconds, runner_id, last_started_at, last_failure_at,
					last_error, consecutive_failures, run_count, failure_count, created_at, updated_at)
				VALUES ('canonical-evm-live-test', 'failed', 10, 60, 'old-host/1', now(), now(), 'read the head', 8, 8, 8,
				        now(), now())`)
			if opener == "the startup guard" {
				if _, err := asRuntime(t, f.db, func(runtime *gorm.DB) (*RecoveryHold, error) {
					return GuardDatabaseIdentity(ctx, runtime)
				}); err != nil {
					t.Fatal(err)
				}
				f.restore(t)
			}
			opened, err := asRuntime(t, f.db, func(runtime *gorm.DB) (*RecoveryHold, error) {
				if opener == "the startup guard" {
					return GuardDatabaseIdentity(ctx, runtime)
				}
				begun, err := BeginRecovery(ctx, runtime, BeginRecoveryRequest{
					RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"})
				return &begun.Hold, err
			})
			if err != nil || opened == nil {
				t.Fatalf("open the recovery: %+v, %v", opened, err)
			}
			if got := f.scalar(t, `SELECT consecutive_failures || '/' || failure_count || ' ' || last_error
				FROM task_health WHERE task_name = 'canonical-evm-live-test'`); got != "0/8 read the head" {
				t.Fatalf("after the opening the restored lane's health is %s, want its streak cleared", got)
			}
			if got := f.scalar(t, `SELECT metadata ->> 'task_failure_streaks_cleared' FROM audit_events
				WHERE id = ?`, opened.AuditEventID); got != "1" {
				t.Fatalf("the opening's audit row counts %s streaks cleared", got)
			}
		})
	}
}

// Run twice by mistake too: its output names the recovery it closed.
func TestRecoveryBeginClosesTheRecoveryItFindsOpen(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	point := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	_, err := BeginRecovery(ctx, f.db, BeginRecoveryRequest{RecoveryPoint: time.Now().Add(time.Hour), Operator: "bob",
		Reason: "restored"})
	if !errors.Is(err, ErrInvalidRecovery) {
		t.Fatalf("a future point = %v", err)
	}
	begin := func(point time.Time) (RecoveryHold, string) {
		t.Helper()
		output, err := asRuntime(t, f.db, func(runtime *gorm.DB) (string, error) {
			var output strings.Builder
			err := runRecoveryBegin(ctx, runtime, &output, []string{"-recovery-point", point.Format(time.RFC3339),
				"-operator", "bob", "-reason", "restored from the 09:00 recovery point"})
			return output.String(), err
		})
		if err != nil {
			t.Fatal(err)
		}
		hold, err := openHold(f.db, "")
		if err != nil || hold == nil {
			t.Fatalf("the open recovery = %+v, %v", hold, err)
		}
		return *hold, output
	}
	first, output := begin(point)
	if first.Cause != RecoveryCauseDeclared || !first.RestoredThrough.Equal(point) || first.OpenedBy != "cli:bob" ||
		first.OpenReason != "restored from the 09:00 recovery point" || strings.Contains(output, "Closed recovery") {
		t.Fatalf("begin = %+v:\n%s", first, output)
	}
	before := first
	for _, declared := range []time.Time{point.Add(time.Minute), point.Add(-time.Minute)} {
		again, output := begin(declared)
		want := declared
		if before.RestoredThrough.Before(want) {
			want = before.RestoredThrough
		}
		if again.ID == before.ID || !again.RestoredThrough.Equal(want) {
			t.Fatalf("begin at %s = %+v, want a new hold back to %s", declared, again, want)
		}
		requireSaid(t, output, "Closed recovery "+before.ID.String(), "reaching back to "+stamp(want))
		requireSaid(t, f.status(t), "it found recovery "+before.ID.String())
		before = again
	}
	if got := f.scalar(t, `SELECT count(*) || ' of ' || (SELECT count(*) FROM recovery_holds) FROM recovery_holds
		WHERE accepted_at IS NULL AND public.recovery_hold_open()`); got != "1 of 3" {
		t.Fatalf("%s holds are open", got)
	}
	if _, err := asRuntime(t, f.db, func(runtime *gorm.DB) (string, error) {
		return "", runtime.Exec(`UPDATE recovery_holds SET restored_through = now()`).Error
	}); testutil.PostgresCode(err) != "42501" {
		t.Fatalf("the api's role moves a recovery's reach: %v", err)
	}
}

// Before: a backup taken during an open recovery, scanned, brought it back as finished: the accept passed before the
// scanner had read one block since the restore, and the lane took the payout the lost database had paid.
func TestABackupTakenDuringARecoveryWaitsForEveryScannerAgain(t *testing.T) {
	f := newRecoveryFixture(t)
	first := f.begin(t)
	f.scanned(t)
	restore := testutil.Dump(t, f.db)
	if _, err := f.accept(t); err != nil {
		t.Fatalf("accept the first recovery: %v", err)
	}

	restored := *f
	restored.db = restore(t)
	lane, err := outbound.NewStore(restored.db, outbound.Lane{Name: "tron", Namespace: "tron", Protocol: "tron"})
	if err != nil {
		t.Fatal(err)
	}
	restored.lane = lane
	if second := restored.begin(t); second.ID == first.ID || !strings.Contains(second.OpenReason, first.ID.String()) {
		t.Fatalf("recovery-begin on the backup opened %+v, want one that closes the backup's own %s", second, first.ID)
	}
	_, err = restored.accept(t)
	requireSaid(t, requireRecoveryRefusal(t, err, RecoveryNotSettled).Message,
		"has not yet read the blocks of the first 5 minutes")
	if lease, err := restored.claim(t); !errors.Is(err, outbound.ErrNoWork) {
		t.Fatalf("the restored lane took %s, which the lost database had paid (%v)", lease.WithdrawalID, err)
	}
}

// Before: a standby promoted while the api ran, or a restore nobody declared, brought back a recovery with every step
// done: the accept closed it and recorded the new cluster, so nothing ever held what the lost database had paid.
func TestARecoveryOpenedOnAnotherClusterIsNotAccepted(t *testing.T) {
	f := newRecoveryFixture(t)
	const elsewhere = "this recovery was opened on another cluster: run recovery-begin"
	overdue := f.overduePayout(t)
	f.begin(t)
	f.scanned(t)
	f.restore(t)
	_, err := failPayoutAsRuntime(t, f.db, failRequest(t, f.db, overdue))
	requireDoorRefusal(t, err, PayoutApprovalWhileRecover)
	_, err = f.accept(t)
	if refusal := requireRecoveryRefusal(t, err, RecoveryNotSettled); !strings.HasSuffix(refusal.Message,
		"stays open:\n  - "+elsewhere) {
		t.Fatalf("on another cluster the accept says %q, want that alone", refusal.Message)
	}
	requireSaid(t, f.status(t), "Before recovery-accept:\n  - "+elsewhere)
	if lease, err := f.claim(t); !errors.Is(err, outbound.ErrNoWork) {
		t.Fatalf("the lane took %s, which the lost database had paid (%v)", lease.WithdrawalID, err)
	}
	f.begin(t)
	f.scanned(t)
	requireSaid(t, f.status(t), "nothing holds it: recovery-accept")
	// An identity nobody can read proves no other cluster.
	f.restore(t)
	testutil.MustExec(t, f.db, `
		CREATE OR REPLACE FUNCTION public.database_identity_now(OUT system_identifier text, OUT timeline bigint)
		    LANGUAGE sql AS $$ SELECT NULL::text, NULL::bigint $$`)
	if _, err := f.accept(t); err != nil {
		t.Fatalf("accept on an unreadable identity: %v", err)
	}
}

// Nothing is recorded that the network has not confirmed, and nothing is written at all until everything can be: a
// treasury no wallets row holds has no incident to raise, so the accept refuses by name.
func TestTheAcceptRecordsConfirmedTransfersOrNothing(t *testing.T) {
	f := newRecoveryFixture(t)
	written := func() string {
		return f.scalar(t, `SELECT (SELECT count(*) FROM treasury_incidents) || '/' || (SELECT count(*) FROM audit_events
			WHERE metadata ? 'recovery_id') || '/' || (SELECT last_index FROM wallet_meta) || '/' ||
			(SELECT status FROM withdrawals)`)
	}
	_, err := f.accept(t)
	requireRecoveryRefusal(t, err, RecoveryNotOpen)
	f.begin(t)
	pending := f.landed(t, paidHash, recoveryDestination, "2.5", 1100000, 0)
	testutil.MustExec(t, f.db, `UPDATE chain_transactions SET state = 'detected', current_confirmation_count = 0,
		remaining_confirmation_count = required_confirmation_count, progress_percent = 0, confirmed_at = NULL
		WHERE id = ?`, pending)
	f.scanned(t)
	const waits = "treasury transfer " + paidHash + " on reconciliation resolution test, which the restored database did " +
		"not know, is not confirmed yet"
	requireSaid(t, f.status(t), "  - "+waits)
	_, err = f.accept(t)
	if refusal := requireRecoveryRefusal(t, err, RecoveryNotSettled); !strings.Contains(refusal.Message, waits) ||
		strings.Contains(refusal.Message, "has not yet read the blocks") {
		t.Fatalf("the accept over an unconfirmed transfer: %s", refusal.Message)
	}
	testutil.MustExec(t, f.db, `UPDATE chain_transactions SET state = 'confirmed', confirmed_at = now(),
		current_confirmation_count = required_confirmation_count, remaining_confirmation_count = 0, progress_percent = 100
		WHERE id = ?`, pending)
	var treasury []map[string]any
	if err := f.db.Raw(`DELETE FROM wallets WHERE derivation_index = 0 RETURNING id, address, meta_id, derivation_path`).
		Scan(&treasury).Error; err != nil || len(treasury) != 1 {
		t.Fatalf("premise: the treasury's row is %v, %v", treasury, err)
	}
	_, err = f.accept(t)
	requireSaid(t, requireRecoveryRefusal(t, err, RecoveryTreasuryUnrecorded).Message, paidHash, f.network.String(),
		"recreate the api with the network configured")
	if got := written(); got != "0/0/3/queued" {
		t.Fatalf("the refused accept wrote %s", got)
	}
	testutil.MustExec(t, f.db, `INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
		VALUES (?, ?, ?, 0, ?)`, treasury[0]["id"], treasury[0]["address"], treasury[0]["meta_id"],
		treasury[0]["derivation_path"])
	if _, err := f.accept(t); err != nil {
		t.Fatal(err)
	}
	if got := written(); !strings.HasPrefix(got, "1/3/") || !strings.HasSuffix(got, "/needs_approval") {
		t.Fatalf("the accept wrote %s", got)
	}
}

// One transaction: whichever of its writes fails, the recovery stays open and nothing is changed.
func TestAnAcceptThatFailsAnywhereWritesNothing(t *testing.T) {
	f := newRecoveryFixture(t)
	f.landed(t, paidHash, recoveryDestination, "2.5", 1100000, 0)
	f.begin(t)
	f.scanned(t)
	state := func() string {
		return f.scalar(t, `SELECT (SELECT count(*) FROM treasury_incidents) || '/' || (SELECT count(*) FROM audit_events) ||
			'/' || (SELECT last_index FROM wallet_meta) || '/' || (SELECT status FROM withdrawals) || '/' ||
			(SELECT count(*) FROM outbox_events) || '/' || (SELECT count(*) FROM recovery_holds WHERE accepted_at IS NULL)`)
	}
	testutil.MustExec(t, f.db, `CREATE FUNCTION public.fail_the_accept() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'this write fails'; END $$`)
	before := state()
	for _, write := range []string{"INSERT ON treasury_incidents", "UPDATE ON withdrawals", "UPDATE ON wallet_meta",
		"UPDATE ON recovery_holds", "INSERT OR UPDATE ON database_identities"} {
		testutil.MustExec(t, f.db, `CREATE TRIGGER fail_the_accept BEFORE `+write+
			` FOR EACH ROW EXECUTE FUNCTION public.fail_the_accept()`)
		if _, err := f.accept(t); err == nil || !strings.Contains(err.Error(), "this write fails") {
			t.Fatalf("the accept with a failing %s = %v", write, err)
		}
		if after := state(); after != before {
			t.Errorf("a failed %s left %s, want %s", write, after, before)
		}
		testutil.MustExec(t, f.db, `DROP TRIGGER fail_the_accept ON `+write[strings.LastIndex(write, " ")+1:])
	}
	if _, err := f.accept(t); err != nil {
		t.Fatal(err)
	}
}

// A transfer an earlier recovery, or the treasury branch, raised keeps its incident and the person's answer; the accept
// adds only the assets it does not name.
func TestTheAcceptLeavesAnIncidentAPersonMayHaveAnswered(t *testing.T) {
	f := newRecoveryFixture(t)
	f.begin(t)
	f.scanned(t)
	answered := f.landed(t, paidHash, recoveryDestination, "2.5", 1100000, 0)
	incident := f.incident(t, answered, "outside_outflow")
	if err := f.acknowledge(t, incident, true); err != nil {
		t.Fatal(err)
	}
	if _, err := f.accept(t); err != nil {
		t.Fatal(err)
	}
	if got := f.scalar(t, `SELECT string_agg(id || ' ' || paid_no_payout, ',') FROM treasury_incidents
		WHERE chain_transaction_id = ?`, answered); got != incident.String()+" true" {
		t.Fatalf("the incidents of an answered transfer are %s", got)
	}
}

// The backup held an incident for one asset a transaction moved: the accept raises the one for its other asset, which
// holds an equal payout of it.
func TestTheAcceptRecordsTheOtherAssetOfATransactionWithAnIncident(t *testing.T) {
	f := newRecoveryFixture(t)
	coin, token := uuid.New(), uuid.New()
	testutil.MustExec(t, f.db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, 'recovery-token', 'Token', 'TKN')`, coin)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_assets (id, blockchain_id, asset_key, standard, amount_model, decimals, identity,
			registered_revision, coin_id, state, reason_code)
		VALUES (?, ?, 'tron_trc20:TG3XXyExBkPp9nzdajDZsozEu4BkaSJozs', 'tron_trc20', 'atomic_integer', 6,
		        '{"contract_address":"TG3XXyExBkPp9nzdajDZsozEu4BkaSJozs"}', 1, ?, 'pending_validation', 'test')`,
		token, f.network, coin)
	f.begin(t)
	f.scanned(t)
	transfer := f.landed(t, paidHash, recoveryDestination, "2.5", 1100000, 0)
	incident := f.incident(t, transfer, "outside_outflow")
	onToken := *f
	onToken.native = token
	onToken.inTheSameTransaction(t, transfer, "tron_trc20_transfer", f.family.treasury, recoveryDestination, "4")
	if _, err := f.accept(t); err != nil {
		t.Fatal(err)
	}
	if got := f.scalar(t, `SELECT string_agg(amount || ' ' || (chain_asset_id = ?), ',' ORDER BY amount DESC)
		FROM treasury_incidents WHERE chain_transaction_id = ?`, token, transfer); got != "-2.5 false,-4 true" {
		t.Fatalf("the incidents of the transaction are %s", got)
	}
	// Each asset holds its own: the coin's part paid no payout, and the token's incident holds none of the coin.
	const holds = `SELECT public.payout_repeats_outflow(?) || ' ' || (SELECT count(*) FROM public.payout_held_by(?))`
	before := f.scalar(t, holds, f.payout, f.payout)
	if err := f.acknowledge(t, incident, true); err != nil {
		t.Fatal(err)
	}
	if after := f.scalar(t, holds, f.payout, f.payout); before != "true 1" || after != "false 0" {
		t.Fatalf("the coin's payout is held %s, then %s, want true 1 until its incident is answered", before, after)
	}
}

// Another movement of f.native in the transaction's block and row.
func (f *recoveryFixture) inTheSameTransaction(t *testing.T, transaction uuid.UUID, kind, from, to, amount string) {
	t.Helper()
	var block uuid.UUID
	var hash string
	if err := f.db.Raw(`SELECT inclusion_block_id, inclusion_block_hash FROM chain_transactions WHERE id = ?`,
		transaction).Row().Scan(&block, &hash); err != nil {
		t.Fatal(err)
	}
	f.event(t, transaction, block, hash, f.family.prefix+":"+hash+":log:1", kind,
		map[string]string{"from:" + from: "-" + amount, "to:" + to: amount}, "balance_delta")
}

// Before: a payout the old database paid but the restored one marked failed had been given back by its merchant, and
// nothing said the customer had it twice. The accept stops at it, writes nothing, and goes on once the operator names it.
func TestTheAcceptStopsAtATransferThatPaidAPayoutMarkedFailed(t *testing.T) {
	for _, tc := range []struct {
		name string
		// Opened by the api, whose reach is its last start: a failure before the opening may be the old database's own.
		byTheApi  bool
		failedAgo string
		more      string
		stops     bool
	}{
		{"failed during a declared recovery's reach", false, "30 seconds", "", true},
		{"failed before a declared recovery's reach", false, "2 hours", "", false},
		{"failed during a declared recovery's reach, then two failovers", false, "30 minutes", "failed over", true},
		{"the api opened it, failed since", true, "0 seconds", "", true},
		{"the api opened it, failed before", true, "1 hour", "", false},
		{"the api opened it, failed before, and a person began it again", true, "1 hour", "begun again", false},
		{"a person said it paid no payout", false, "30 seconds", "answered", false},
		{"the backup held its incident, which nobody answered", false, "30 seconds", "incident", true},
		{"another paid that amount to it in a treasury's transaction", false, "30 seconds", "not the treasury's", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRecoveryFixture(t)
			failed := f.overduePayout(t)
			fail := func() {
				testutil.MustExec(t, f.db, `
					UPDATE withdrawals SET status = 'failed', failure_code = 'failed_by_operator', failure_message = 'a test',
					       next_attempt_at = NULL, completed_at = clock_timestamp() - ?::interval, updated_at = now()
					 WHERE id = ?`, tc.failedAgo, failed)
			}
			if tc.byTheApi {
				f.restore(t)
				testutil.MustExec(t, f.db, `UPDATE database_identities SET recorded_at = now() - interval '2 hours'`)
				if tc.failedAgo != "0 seconds" {
					fail()
				}
				if hold, err := GuardDatabaseIdentity(context.Background(), f.db); err != nil || hold == nil {
					t.Fatalf("the guard opened %+v (%v)", hold, err)
				}
				if tc.more == "begun again" {
					f.begin(t)
				}
			} else {
				f.begin(t)
			}
			f.scanned(t)
			if !tc.byTheApi || tc.failedAgo == "0 seconds" {
				fail()
			}
			if tc.more == "failed over" {
				testutil.MustExec(t, f.db, `UPDATE recovery_holds SET restored_through = restored_through - interval '1 hour'`)
				for range 2 {
					f.restore(t)
					if hold, err := GuardDatabaseIdentity(context.Background(), f.db); err != nil || hold == nil {
						t.Fatalf("the guard opened %+v (%v)", hold, err)
					}
				}
				f.scanned(t)
			}
			incidents := "0"
			switch tc.more {
			case "not the treasury's":
				const another = "TLsV52sRDL79HXGGm9yzwKibb6BeruhUzy"
				transfer := f.landed(t, paidHash, another, "3", 1100000, 0)
				f.inTheSameTransaction(t, transfer, "tron_native_transfer", another, f.family.destination, "1")
			case "answered", "incident":
				incidents = "1"
				incident := f.incident(t, f.landed(t, paidHash, f.family.destination, "1", 1100000, 0), "outside_outflow")
				if tc.more == "answered" {
					if err := f.acknowledge(t, incident, true); err != nil {
						t.Fatal(err)
					}
				}
			default:
				f.landed(t, paidHash, f.family.destination, "1", 1100000, 0)
			}
			external := f.scalar(t, `SELECT external_id FROM withdrawals WHERE id = ?`, failed)
			named := "payout " + failed.String() + " (external_id " + external + ") is marked failed (failed_by_operator at "
			if status := f.status(t); strings.Contains(status, named) != tc.stops {
				t.Fatalf("recovery-status names the failed payout = %v, want %v:\n%s", !tc.stops, tc.stops, status)
			}
			if !tc.stops {
				if _, err := f.accept(t); err != nil {
					t.Fatal(err)
				}
				return
			}
			_, err := f.accept(t, AcceptRecoveryRequest{PaidFailedPayouts: []uuid.UUID{f.payout}})
			requireSaid(t, requireRecoveryRefusal(t, err, RecoveryFailedPayoutPaid).Message, named, "transfer "+paidHash,
				"-paid-failed-payout "+failed.String())
			if got := f.scalar(t, `SELECT count(*) || ' ' || (SELECT status FROM withdrawals WHERE id = ?)
				FROM treasury_incidents`, f.payout); got != incidents+" queued" {
				t.Fatalf("the stopped accept wrote %s", got)
			}
			out, err := cliAs(t, f.db, f.printedAccept(t, "")...)
			if err != nil {
				t.Fatalf("accept naming the payout: %v\n%s", err, out)
			}
			requireSaid(t, out, "tell its merchant: "+named)
			if got := f.scalar(t, `SELECT metadata ->> 'paid_failed_payouts' FROM audit_events
				WHERE action = 'recovery.accepted'`); got != `["`+failed.String()+`"]` {
				t.Fatalf("the accept's audit row names %s", got)
			}
		})
	}
}

// Every payout that was not sent waits for a person after a restore, whatever the old database had done to it; one a
// lane still works on, or that signed something that may land, holds the accept until time ends that.
func TestTheAcceptSendsEveryUnsentPayoutToApproval(t *testing.T) {
	f := newRecoveryFixture(t)
	queued := f.payout
	limited, approved := f.awaitingApproval(t, "3"), f.awaitingApproval(t, "4")
	if err := f.approve(t, approved); err != nil {
		t.Fatal(err)
	}
	spent := f.spentPayout(t)
	// What the old database's lane last said of it: approved, its page showed that as today's reason.
	testutil.MustExec(t, f.db, `UPDATE withdrawals SET last_error = 'treasury_nonce_drift',
		last_error_at = clock_timestamp(), updated_at = clock_timestamp() WHERE id = ?`, approved)
	// Claimed when the backup was taken; its worker died with the old database.
	claimed, err := f.claim(t)
	if err != nil {
		t.Fatal(err)
	}
	hold := f.begin(t)
	f.scanned(t)
	const working = "1 payout(s) on reconciliation resolution test signed a transaction that may still land, or are " +
		"still being sent"
	requireSaid(t, f.status(t), working)
	_, err = f.accept(t)
	requireSaid(t, requireRecoveryRefusal(t, err, RecoveryNotSettled).Message, working)
	testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE withdrawals SET lease_acquired_at = clock_timestamp() - interval '2 minutes',
			lease_expires_at = clock_timestamp() - interval '1 minute' WHERE id = ?`, claimed.WithdrawalID)
	})
	accepted, err := f.accept(t)
	if err != nil || len(accepted.Plan.Payouts) != 4 {
		t.Fatalf("accept sent %d payouts to approval, %v; want 4", len(accepted.Plan.Payouts), err)
	}
	if got := f.scalar(t, `SELECT string_agg(DISTINCT status || ' ' || approval_reason || ' ' ||
		(approved_by IS NULL AND approved_at IS NULL AND lease_owner IS NULL AND next_attempt_at IS NULL AND
			last_error IS NULL AND last_error_at IS NULL)::text, ',')
		FROM withdrawals`); got != "needs_approval "+restoredPayoutReason+" true" {
		t.Fatalf("the payouts are %s", got)
	}
	if got := f.scalar(t, `SELECT before_state ->> 'status' || ' ' || (before_state ->> 'approval_reason') || ' ' ||
		(before_state ->> 'approved_by') FROM audit_events WHERE action = 'withdrawal.sent_to_approval'
		AND target_id = ? AND metadata ->> 'recovery_id' = ?`, approved, hold.ID); got !=
		"queued over the limit owner@example.test" {
		t.Fatalf("the audit row of the approved payout keeps %s", got)
	}
	if lease, err := f.claim(t); !errors.Is(err, outbound.ErrNoWork) {
		t.Fatalf("the lane claimed %s with no person's word", lease.WithdrawalID)
	}
	// The approval from before the restore queues nothing; a new one does, with attempts to spend.
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		err = runtime.Exec(`UPDATE withdrawals SET status = 'queued', approved_by = 'owner@example.test',
			approved_at = clock_timestamp(), next_attempt_at = clock_timestamp(), updated_at = clock_timestamp()
			WHERE id = ?`, approved).Error
	})
	if err == nil || !strings.Contains(err.Error(), "only an approval queues a payout that waits for one") {
		t.Fatalf("the old approval queued the payout again: %v", err)
	}
	for _, payout := range []uuid.UUID{spent, approved, queued, limited} {
		if err := f.approve(t, payout); err != nil {
			t.Fatal(err)
		}
		if lease, err := f.claim(t); err != nil || lease.WithdrawalID != payout {
			t.Fatalf("approved, %s is not claimed: %+v, %v", payout, lease, err)
		}
	}
}

// The schema's half of the move to approval: only while a recovery is open, and never for a claim that still runs.
func TestOnlyAnOpenRecoverySendsAPayoutToApproval(t *testing.T) {
	f := newRecoveryFixture(t)
	waiting := f.awaitingApproval(t, "3")
	send := func(payout uuid.UUID) error {
		_, err := asRuntime(t, f.db, func(runtime *gorm.DB) (struct{}, error) {
			return struct{}{}, runtime.Exec(`UPDATE withdrawals SET status = 'needs_approval', approval_reason = 'again',
				next_attempt_at = NULL, lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
				updated_at = clock_timestamp() WHERE id = ?`, payout).Error
		})
		return err
	}
	refused := func(payout uuid.UUID, state string) {
		t.Helper()
		if err := send(payout); testutil.PostgresCode(err) != "23514" ||
			!strings.Contains(err.Error(), "only an open recovery sends a payout to approval") {
			t.Fatalf("%s: %v, want the refusal", state, err)
		}
	}
	refused(f.payout, "a queued payout with no recovery")
	refused(waiting, "another reason with no recovery")
	if _, err := f.claim(t); err != nil {
		t.Fatal(err)
	}
	f.begin(t)
	refused(f.payout, "a payout its lane works on")
	if err := send(waiting); err != nil {
		t.Fatalf("a new reason during the recovery: %v", err)
	}
	if err := f.db.Exec(`UPDATE withdrawals SET approval_reason = 'again' WHERE id = ?`, f.payout).Error; err == nil ||
		!strings.Contains(err.Error(), "withdrawal command identity is immutable") {
		t.Fatalf("a reason on a payout that waits for no approval: %v, want the refusal", err)
	}
}

// A payout another session ends while the accept starts: the accept waits for it and reads it ended.
func TestTheAcceptReadsThePayoutsUnderTheirLocks(t *testing.T) {
	f := newRecoveryFixture(t)
	waiting := f.awaitingApproval(t, "3")
	f.begin(t)
	f.scanned(t)
	ending := f.db.Begin()
	t.Cleanup(func() { ending.Rollback() })
	testutil.MustExec(t, ending, `UPDATE withdrawals SET status = 'failed', failure_code = 'rejected_by_operator',
		failure_message = 'a test', completed_at = clock_timestamp(), updated_at = clock_timestamp() WHERE id = ?`, waiting)
	type outcome struct {
		accepted AcceptedRecovery
		err      error
	}
	done := make(chan outcome, 1)
	go func() {
		accepted, err := AcceptRecovery(context.Background(), f.db, AcceptRecoveryRequest{Operator: "alice", Reason: "read"})
		done <- outcome{accepted, err}
	}()
	for deadline := time.Now().Add(20 * time.Second); f.scalar(t, `SELECT count(*)::text FROM pg_stat_activity
		WHERE datname = current_database() AND wait_event_type = 'Lock'`) == "0"; time.Sleep(5 * time.Millisecond) {
		if len(done) > 0 || time.Now().After(deadline) {
			t.Fatalf("the accept never waited for the payout being ended: %+v", <-done)
		}
	}
	if err := ending.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if got := <-done; got.err != nil || len(got.accepted.Plan.Payouts) != 1 {
		t.Fatalf("the accept beside a payout being ended: %d payouts, %v; want the other one", len(got.accepted.Plan.Payouts),
			got.err)
	}
}

func evmHash(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return "0x" + hex.EncodeToString(sum[:])
}

// An EVM send never expires, so while a restored payout there is not yet sent the accept waits for the payout lane's
// checked treasury nonce: one whose every attempt is spent or that waits for approval too.
// A send another node's mempool still holds passed that clean reading, and a new send at the next nonce could
// land beside it. The accept takes the highest nonce each EVM treasury sent on the old instance and waits until the
// nonces are known taken past it; a network with no EVM treasury needs no statement.
func TestAnEVMRecoveryWaitsForTheTreasuryNonceCheck(t *testing.T) {
	for _, waiting := range []string{"spent", "needs approval"} {
		t.Run(waiting, func(t *testing.T) {
			f := newRecoveryFixtureOn(t, evmRecovery)
			f.landed(t, evmHash("paid"), strings.ToLower(evmRecovery.destination), "7", 21_000_000_000_000, 0)
			if waiting == "spent" {
				f.spentPayout(t)
			} else {
				f.awaitingApproval(t, "3")
			}
			f.end(t, f.payout)
			// An EVM network without a treasury.
			seedEVMRecoveryNetwork(t, f.db, "no treasury", "17000")
			hold := f.begin(t)
			f.scanned(t)
			five := uint64(5)
			refused := func(stated map[uuid.UUID]*uint64, code string, wants ...string) string {
				t.Helper()
				_, err := f.accept(t, AcceptRecoveryRequest{OldEVMNonces: stated})
				refusal := requireRecoveryRefusal(t, err, code)
				requireSaid(t, refusal.Message, wants...)
				return refusal.Message
			}
			refused(map[uuid.UUID]*uint64{f.network: &five}, RecoveryNotSettled,
				"the EVM payout lane has not yet checked the treasury nonce on recovery test")
			// As the payout lane records it once the nonce it would sign at is checked.
			testutil.MustExec(t, f.db, `INSERT INTO recovery_send_readings (hold_id, blockchain_id) VALUES (?, ?)`,
				hold.ID, f.network)
			if said := refused(nil, RecoveryOldSendsUnstated, "no -old-evm-nonce "+f.network.String()+
				"=<n> states the highest nonce of a transaction the old instance sent from the recovery test treasury",
				"one only signed does not count"); strings.Contains(said, "no treasury") {
				t.Fatalf("the accept asks for a network with no EVM treasury: %s", said)
			}
			stranger := uuid.New()
			refused(map[uuid.UUID]*uint64{f.network: &five, stranger: nil}, RecoveryOldSendsUnstated,
				"-old-evm-nonce names "+stranger.String()+", which holds no EVM treasury")
			// Nonce 5 sent there: refused while the nonces are known taken below 5, and below 5 still at an answer of 5.
			for _, answered := range []int64{0, 5} {
				if answered > 0 {
					f.nonceAnswered(t, answered)
					f.scanned(t)
				}
				refused(map[uuid.UUID]*uint64{f.network: &five}, RecoveryOldSendsUnstated, fmt.Sprintf(
					"the recovery test treasury's nonces below %d alone are this database's own or proven taken, and "+
						"nonce 5 is stated sent. If an explorer shows that one in a block, the EVM payout lane has still "+
						"to read the treasury's nonce past it", answered), "Only if no node or explorer shows it, state")
			}
			f.nonceAnswered(t, 6)
			f.scanned(t)
			if out, err := cliAs(t, f.db, f.printedAccept(t, "5")...); err != nil {
				t.Fatalf("accept with nonce 5 taken: %v\n%s", err, out)
			}
			if got := f.scalar(t, `SELECT metadata -> 'old_evm_nonces' ->> ? FROM audit_events WHERE action = 'recovery.accepted'`,
				f.network.String()); got != "5" {
				t.Fatalf("the accept's audit row records the statement %q, want 5", got)
			}
		})
	}
}

// Every nonce below the restored database's cursor is one it signed or adopted, so it tracks the send there: a statement
// below the cursor needs no answer from the chain.
func TestTheRestoredCursorCountsTheNoncesBelowItTaken(t *testing.T) {
	f := newRecoveryFixtureOn(t, evmRecovery)
	hold := f.begin(t)
	f.scanned(t)
	testutil.MustExec(t, f.db, `INSERT INTO recovery_send_readings (hold_id, blockchain_id) VALUES (?, ?)`,
		hold.ID, f.network)
	// The restored database signed through nonce 5 (the guard of the fixture's chain code steps aside).
	testutil.WithTriggersDisabled(t, f.db, "evm_account_nonce_states", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO evm_account_nonce_states (id, blockchain_id, address, next_nonce)
			VALUES (gen_random_uuid(), ?, ?, 6)`, f.network, strings.ToLower(evmRecovery.treasury))
	})
	accept := func(nonce uint64) error {
		_, err := f.accept(t, AcceptRecoveryRequest{OldEVMNonces: map[uuid.UUID]*uint64{f.network: &nonce}})
		return err
	}
	requireSaid(t, requireRecoveryRefusal(t, accept(6), RecoveryOldSendsUnstated).Message,
		"nonces below 6 alone are this database's own or proven taken, and nonce 6")
	if err := accept(5); err != nil {
		t.Fatalf("the accept with the old instance's highest nonce below the cursor: %v", err)
	}
}

func TestTheOldEVMNonceFlagTakesANetworkAndANonceOrNone(t *testing.T) {
	network := uuid.New()
	stated := oldEVMNonces{}
	for value, refused := range map[string]string{
		network.String() + "=": "the nonce must be a whole number", "evm=3": "write <network id>=",
		network.String() + "=-1": "the nonce must be a whole number", network.String(): "write <network id>=",
	} {
		if err := stated.Set(value); err == nil || !strings.Contains(err.Error(), refused) {
			t.Errorf("-old-evm-nonce %s: %v, want %q", value, err, refused)
		}
	}
	if err := stated.Set(" " + network.String() + " = 41 "); err != nil || stated[network] == nil ||
		*stated[network] != 41 {
		t.Fatalf("-old-evm-nonce with 41 read %v, %v", stated, err)
	}
	if err := stated.Set(network.String() + "=none"); err == nil || !strings.Contains(err.Error(), "stated twice") {
		t.Fatalf("a second statement for one network: %v", err)
	}
	other := uuid.New()
	if err := stated.Set(other.String() + "=none"); err != nil || stated[other] != nil {
		t.Fatalf("-old-evm-nonce with none read %v, %v", stated, err)
	}
}

// Its last attempt was claimed before the point and may have paid after it, so the restored database sees every attempt
// spent and nothing signed: nothing fails it as unsent while the recovery is open, and then a person decides it.
func TestNoSpentPayoutIsFailedAsUnsentDuringARecoveryOrAfterIt(t *testing.T) {
	f := newRecoveryFixture(t)
	spent := f.spentPayout(t)
	reaper, err := withdrawalreaper.NewStore(f.db)
	if err != nil {
		t.Fatal(err)
	}
	reaped := func(state string) {
		t.Helper()
		if failed, err := reaper.FailExhausted(context.Background(), []uuid.UUID{f.network}, 10); err != nil || failed != 0 {
			t.Fatalf("the reaper failed %d payouts %s (%v): the merchant would read one the old database may have paid "+
				"as never sent", failed, state, err)
		}
	}
	f.begin(t)
	reaped("during the recovery")
	f.scanned(t)
	if _, err := f.accept(t); err != nil {
		t.Fatal(err)
	}
	reaped("after it")
	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`, spent); got != "needs_approval" {
		t.Fatalf("the spent payout is %s", got)
	}
}

// The schema's half: no exhausted exit fails a payout while a recovery is open; a transaction that failed on chain does.
func TestTheSchemaFailsNoPayoutAsExhaustedWhileARecoveryIsOpen(t *testing.T) {
	f := newRecoveryFixture(t)
	spent := f.spentPayout(t)
	fence, err := strconv.ParseInt(f.scalar(t, `SELECT lease_fencing_token::text FROM withdrawals WHERE id = ?`,
		spent), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	failAs := func(id uuid.UUID, code string) error {
		_, err := asRuntime(t, f.db, func(runtime *gorm.DB) (struct{}, error) {
			return struct{}{}, runtime.Transaction(func(tx *gorm.DB) error {
				if code == outbound.AttemptsExhaustedCode {
					return outbound.FailExhausted(tx, id, fence, "lane")
				}
				return tx.Exec(`
					UPDATE withdrawals
					   SET status = 'failed', failure_code = ?, failure_message = 'a test failure',
					       last_error = ?, last_error_at = clock_timestamp(),
					       next_attempt_at = NULL, completed_at = clock_timestamp(), updated_at = clock_timestamp()
					 WHERE id = ?`, code, code, id).Error
			})
		})
		return err
	}
	accept := testutil.OpenRecoveryHold(t, f.db)
	var pgErr *pgconn.PgError
	if err := failAs(spent, outbound.AttemptsExhaustedCode); !errors.As(err, &pgErr) || pgErr.Code != "55000" ||
		!strings.Contains(pgErr.Message, "keeps its last attempt while a point-in-time recovery is open") {
		t.Fatalf("failing it as attempts_exhausted during the recovery: %v, want the hold's refusal", err)
	}
	if err := failAs(f.payout, "failed_by_operator"); err != nil {
		t.Fatalf("another failure during the recovery: %v", err)
	}
	accept()
	if err := failAs(spent, outbound.AttemptsExhaustedCode); err != nil {
		t.Fatalf("the lane's exhausted exit once the recovery is accepted: %v", err)
	}
	if got := f.scalar(t, `SELECT status || '/' || failure_code FROM withdrawals WHERE id = ?`,
		spent); got != "failed/attempts_exhausted" {
		t.Fatalf("after the accept the spent payout is %s", got)
	}
	// Only the move is held: a later recovery refuses no write that leaves a payout already failed as it was.
	testutil.OpenRecoveryHold(t, f.db)
	testutil.MustExec(t, f.db, `UPDATE withdrawals SET status = status WHERE id = ?`, spent)
}

// A database that does not say which cluster it is (a provider that hides pg_control_system, a standby): detection is
// off and holds nothing, so recovery-begin is the guard there.
func TestAnUnreadableDatabaseIdentityHoldsNothing(t *testing.T) {
	f := newRecoveryFixture(t)
	f.restore(t)
	testutil.MustExec(t, f.db, `
		CREATE OR REPLACE FUNCTION public.database_identity_now(OUT system_identifier text, OUT timeline bigint)
		    LANGUAGE sql AS $$ SELECT NULL::text, NULL::bigint $$`)
	if got := f.scalar(t, `SELECT public.recovery_hold_open()::text`); got != "false" {
		t.Fatalf("recovery_hold_open() = %s on an unreadable identity", got)
	}
	hold, err := asRuntime(t, f.db, func(runtime *gorm.DB) (*RecoveryHold, error) {
		return GuardDatabaseIdentity(context.Background(), runtime)
	})
	if err != nil || hold != nil {
		t.Fatalf("the startup guard on an unreadable identity opened %+v (%v)", hold, err)
	}
	if lease, err := f.claim(t); err != nil || lease.WithdrawalID != f.payout {
		t.Fatalf("an unreadable identity held the lane: %+v, %v", lease, err)
	}
}

const (
	knownHash   = "ee55000000000000000000000000000000000000000000000000000000000005"
	sweptHash   = "ff66000000000000000000000000000000000000000000000000000000000006"
	othersHash  = "ab77000000000000000000000000000000000000000000000000000000000007"
	earlierHash = "cd88000000000000000000000000000000000000000000000000000000000008"
	lateHash    = "de99000000000000000000000000000000000000000000000000000000000009"
	betweenHash = "efa0000000000000000000000000000000000000000000000000000000000010"
)

// Set by race_detector_test.go.
var raceDetector bool

// Attacker-chosen dust: a million transfers read since the point, each paying one of ours from a stranger. Both doors
// that read them do so inside a minute and a half on statistics from before the dust, on none and on fresh ones; then
// recovery-accept records the one treasury transfer among them.
func TestTheRecoveryDoorsFitAMillionTransfersOnAnyStatistics(t *testing.T) {
	testutil.Budget(t)
	// One goroutine: the race detector would find nothing and only slow its seeding.
	if raceDetector {
		t.Skip("writes 4 million rows")
	}
	// Millions of rows: a server of its own.
	testutil.StartOwnPostgres(t)
	const transfers, batch, bound = 1_000_000, 250_000, 90 * time.Second
	f := newRecoveryFixture(t)
	ctx := context.Background()
	seedQueuedPayout(t, f.db, f.network, f.native, 2*time.Hour)
	f.begin(t)
	f.scanned(t)
	// Ten thousand deposit addresses, the dust's among them: recovery-status reads them for each spend it lists.
	testutil.MustExec(t, f.db, `
		WITH made AS (
		    INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
		    SELECT gen_random_uuid(), CASE WHEN n = 1 THEN ? ELSE 'TRecoveryScaleDeposit' || lpad(n::text, 13, '0') END,
		           (SELECT id FROM wallet_meta WHERE blockchain_id = ?), 100 + n, 'm/44h/195h/0h/0/' || (100 + n)
		      FROM generate_series(1, 10000) AS n
		    RETURNING id, address)
		INSERT INTO deposit_wallets (id, blockchain_id, wallet_id, external_id,
		    actual_address_type, address, status, requested_by)
		SELECT made.id, ?, made.id, 'scale-' || made.address, 'default', made.address, 'active', 'recovery scale test'
		  FROM made`, recoveryDestination, f.network, f.network)
	// 500 unknown transfers beside 2,000 payouts marked failed since the point, none paid by them: asked of every pair,
	// the owner's stop takes minutes. Before the ANALYZE, which drops the plans their single inserts leave cached.
	const others = 500
	f.position = 50 // the dust's block
	for n := range others {
		f.landed(t, fmt.Sprintf("%064x", 0x7000+n), recoveryDestination, "8", 1100000, 0)
	}
	// Statistics from before the dust: the fixture analyzed, nothing since.
	testutil.MustExec(t, f.db, `ANALYZE`)
	block := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
		VALUES (?, ?, 50, 'recovery-dust-block', 'recovery-parent', now(), 'canonical')`, block, f.network)
	for from := 1; from <= transfers; from += batch {
		to := min(transfers, from+batch-1)
		testutil.MustExec(t, f.db, `
			INSERT INTO chain_transactions (
				id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state, succeeded,
				sender_address, recipient_address, fee, raw_fee, effective_policy_id, effective_policy_version, required_confirmation_count, current_confirmation_count, remaining_confirmation_count,
				progress_percent, confirmed_at, confirmation_calculated_at, scanner_stale, created_at, updated_at)
			SELECT md5('dust-tx' || n)::uuid, ?, 'dust' || lpad(n::text, 60, '0'), ?, 50, 'recovery-dust-block',
			       'confirmed', true, 'TLsV52sRDL79HXGGm9yzwKibb6BeruhUzy', ?, 0, '0', head.policy_id, policy.version, policy.required_confirmation_count, policy.required_confirmation_count, 0, 100, now(), now(),
			       false, now(), now()
			  FROM generate_series(?::int, ?::int) AS n
			  JOIN confirmation_policy_heads AS head ON head.blockchain_id = ?
			  JOIN confirmation_policies AS policy ON policy.id = head.policy_id`,
			f.network, block, recoveryDestination, from, to, f.network)
		testutil.MustExec(t, f.db, `
			INSERT INTO chain_events (
				id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id, event_key, tx_id, event_kind,
				source, status, finality, allowlist_revision, event_time, created_at, updated_at)
			SELECT md5('dust-event' || n)::uuid, ?, ?, 50, 'recovery-dust-block', md5('dust-tx' || n)::uuid,
			       'tron:dust' || lpad(n::text, 60, '0') || ':native:root', 'dust' || lpad(n::text, 60, '0'),
			       'tron_native_transfer', 'node', 'canonical', 'finalized', 1, now(), now(), now()
			  FROM generate_series(?::int, ?::int) AS n`, f.network, block, from, to)
		testutil.MustExec(t, f.db, `
			INSERT INTO chain_effects (id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address,
			                           amount, raw_amount, kind)
			SELECT gen_random_uuid(), ?, md5('dust-event' || n)::uuid, side.key, side.index, ?, side.address,
			       side.amount, side.raw, 'balance_delta'
			  FROM generate_series(?::int, ?::int) AS n
			 CROSS JOIN (VALUES ('from:TLsV52sRDL79HXGGm9yzwKibb6BeruhUzy', 0, 'TLsV52sRDL79HXGGm9yzwKibb6BeruhUzy',
			                     -0.000001, '-1'),
			                    ('to:' || ?::text, 1, ?::text, 0.000001, '1')) AS side (key, index, address, amount, raw)`,
			f.network, f.native, from, to, recoveryDestination, recoveryDestination)
	}
	testutil.MustExec(t, f.db, `
		INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, amount, destination_type, destination_address, fee_policy,
		    status, requested_by, external_id, failure_code, failure_message, completed_at, next_attempt_at)
		SELECT gen_random_uuid(), ?, ?, 6, 'address', ?, 'normal', 'failed', 'recovery-test', gen_random_uuid()::text,
		       'failed_by_operator', 'failed', clock_timestamp(), NULL FROM generate_series(1, 2000)`,
		f.network, f.native, recoveryDestination)
	// Among them, one treasury transfer the restored database did not know, not confirmed yet.
	treasurys := f.landed(t, otherHash, "TLsV52sRDL79HXGGm9yzwKibb6BeruhUzy", "7", 1100000, 0)
	setState := func(state string) {
		t.Helper()
		testutil.MustExec(t, f.db, `UPDATE chain_transactions SET state = ?::text,
			confirmed_at = CASE ?::text WHEN 'confirmed' THEN now() END,
			current_confirmation_count = CASE ?::text WHEN 'confirmed' THEN required_confirmation_count ELSE 0 END,
			remaining_confirmation_count = CASE ?::text WHEN 'confirmed' THEN 0 ELSE required_confirmation_count END,
			progress_percent = CASE ?::text WHEN 'confirmed' THEN 100 ELSE 0 END WHERE id = ?`, state, state, state, state,
			state, treasurys)
	}
	setState("detected")
	const absent = `
		SELECT (SELECT count(pg_clear_relation_stats('public', relname::text)) FROM pg_class
		         WHERE relnamespace = 'public'::regnamespace
		           AND relname IN ('chain_transactions', 'chain_events', 'chain_effects', 'deposit_wallets')),
		       (SELECT count(pg_clear_attribute_stats('public', attrelid::regclass::text, attname::text, false))
		          FROM pg_attribute WHERE attrelid IN ('public.chain_transactions'::regclass,
		               'public.chain_events'::regclass, 'public.chain_effects'::regclass) AND attnum > 0
		           AND NOT attisdropped)`
	// Each door gets the bound twice over, then is cut: a plan that reads every event per transaction runs for hours.
	timed := func(door string, run func(context.Context) error) error {
		t.Helper()
		cut, cancel := context.WithTimeout(ctx, 2*bound)
		defer cancel()
		started := time.Now()
		err := run(cut)
		took := time.Since(started)
		t.Logf("%s: %s over %d transfers", door, took.Round(time.Millisecond), transfers)
		if took > bound {
			t.Errorf("%s took %s, over %s", door, took.Round(time.Millisecond), bound)
		}
		return err
	}
	accept := func() error {
		return timed("recovery-accept", func(cut context.Context) error {
			_, err := AcceptRecovery(cut, f.db, AcceptRecoveryRequest{Operator: "alice", Reason: "decided"})
			return err
		})
	}
	for _, statistics := range []struct{ name, sql string }{
		{"statistics from before the dust", ""}, {"no statistics", absent},
		{"fresh statistics", `ANALYZE chain_transactions, chain_events, chain_effects, deposit_wallets`},
	} {
		t.Logf("%s:", statistics.name)
		if statistics.sql != "" {
			testutil.MustExec(t, f.db, statistics.sql)
		}
		var status strings.Builder
		if err := timed("recovery-status", func(cut context.Context) error {
			return PrintRecoveryStatus(cut, f.db, &status)
		}); err != nil || !strings.Contains(status.String(), otherHash) {
			t.Errorf("recovery-status: %v\n%s", err, status.String())
		}
		if err := accept(); !strings.Contains(fmt.Sprint(err), "treasury transfer "+otherHash) {
			t.Errorf("the accept: %v, want a refusal naming the one unconfirmed transfer", err)
		}
		if t.Failed() {
			// Each further state would wait out every cut door again.
			t.FailNow()
		}
	}
	// The way out, on no statistics: the transfer confirmed.
	testutil.MustExec(t, f.db, absent)
	setState("confirmed")
	if err := accept(); err != nil {
		t.Fatalf("the accept with every transfer confirmed: %v", err)
	}
	if got := f.scalar(t, `SELECT count(*) || ' ' || bool_or(chain_transaction_id = ?) FROM treasury_incidents`,
		treasurys); got != fmt.Sprint(others+1, " true") {
		t.Fatalf("the accept recorded %s", got)
	}
}

// Before: during a recovery Fail payout failed a restored payout the old database had paid after the point, and the
// merchant had the amount back. No payout of any kind is failed until the accept: the question comes before every other.
func TestFailPayoutWaitsForTheAcceptWhateverThePayout(t *testing.T) {
	f := newRecoveryFixture(t)
	ended, waiting := f.anotherPayout(t, "4", "queued"), f.awaitingApproval(t, "3")
	f.end(t, ended)
	overdue := f.overduePayout(t)
	paid := f.landed(t, paidHash, recoveryDestination, "2.5", 1100000, 0)
	if _, err := paidByAsRuntime(t, f.db, f.payout, paidHash); err != nil {
		t.Fatal(err)
	}
	f.reorgOut(t, paid)
	fail := func(id uuid.UUID) error {
		_, err := failPayoutAsRuntime(t, f.db, failRequest(t, f.db, id))
		return err
	}
	f.restore(t)
	requireDoorRefusal(t, fail(overdue), PayoutApprovalWhileRecover)
	if _, err := GuardDatabaseIdentity(context.Background(), f.db); err != nil {
		t.Fatal(err)
	}
	f.scanned(t)
	for state, id := range map[string]uuid.UUID{"overdue": overdue, "ended": ended, "waiting": waiting,
		"confirmed, its transaction taken by a reorg": f.payout} {
		var refusal *DoorRefusal
		if err := fail(id); !errors.As(err, &refusal) || refusal.Code != PayoutApprovalWhileRecover {
			t.Errorf("a payout %s: Fail payout = %v, want %s", state, err, PayoutApprovalWhileRecover)
		}
	}
	if got := payoutAfterDoor(t, f.db, overdue); got != "queued/-/false events=0 audits=0 case=none" {
		t.Fatalf("a refused Fail payout left the payout %s", got)
	}
}

// A queued payout of 4 whose every attempt is spent, nothing signed.
func (f *recoveryFixture) spentPayout(t *testing.T) uuid.UUID {
	t.Helper()
	id := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, amount, destination_type,
			destination_address, fee_policy, status, requested_by, attempt_count, max_attempts, external_id
		) VALUES (?, ?, ?, 4, 'address', ?, 'normal', 'queued', 'recovery-test', 3, 3, gen_random_uuid()::text)`,
		id, f.network, f.native, f.family.destination)
	return id
}

// Failed for good, as by a person.
func (f *recoveryFixture) end(t *testing.T, payout uuid.UUID) {
	t.Helper()
	testutil.MustExec(t, f.db, `
		UPDATE withdrawals SET status = 'failed', failure_code = 'failed_by_operator', failure_message = 'a test',
		       next_attempt_at = NULL, completed_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = ?`, payout)
}

// An overdue queued payout of 1 of the network's native coin to its destination.
func (f *recoveryFixture) overduePayout(t *testing.T) uuid.UUID {
	t.Helper()
	id := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, amount, destination_type,
			destination_address, fee_policy, status, requested_by, created_at, external_id
		) VALUES (?, ?, ?, 1, 'address', ?, 'normal', 'queued', 'recovery-test',
		          now() - interval '2 hours', gen_random_uuid()::text)`, id, f.network, f.native, f.family.destination)
	return id
}

func (f *recoveryFixture) blockers(t *testing.T, hold RecoveryHold) string {
	t.Helper()
	var plan recoveryPlan
	if err := f.db.Transaction(func(tx *gorm.DB) (err error) {
		plan, err = planRecovery(tx, hold)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return strings.Join(plan.Waits, "\n")
}

// As the EVM payout lane keeps a node's answer: the treasury's nonce at the scanner's newest block, which it has read.
func (f *recoveryFixture) nonceAnswered(t *testing.T, accountNonce int64) {
	t.Helper()
	testutil.MustExec(t, f.db, `
		UPDATE chain_sync_checkpoints AS checkpoint
		   SET next_position = block.position + 1, last_block_id = block.id, last_block_hash = block.block_hash
		  FROM chain_blocks AS block
		 WHERE checkpoint.blockchain_id = ? AND block.blockchain_id = checkpoint.blockchain_id AND block.position = ?`,
		f.network, f.position)
	testutil.MustExec(t, f.db, `
		INSERT INTO evm_nonce_consumption_proofs (
			blockchain_id, address, nonce, block_id, block_position, block_hash, account_nonce, provider, observed_by,
			followed_reorg_depth)
		SELECT blockchain_id, ?, ?::numeric - 1, id, position, block_hash, ?::numeric, 'recovery-test', 'recovery-test', 64
		  FROM chain_blocks WHERE blockchain_id = ? AND position = ?`,
		strings.ToLower(f.family.treasury), accountNonce, accountNonce, f.network, f.position)
}

// As the lane records it: its node's pending nonce above the gateway's cursor, after the recovery opened.
func (f *recoveryFixture) drifted(t *testing.T, pending, next int64) {
	t.Helper()
	testutil.MustExec(t, f.db, `
		INSERT INTO evm_treasury_nonce_drifts (blockchain_id, address, pending_nonce, next_nonce) VALUES (?, ?, ?, ?)
		ON CONFLICT (blockchain_id, address) DO UPDATE
		   SET pending_nonce = EXCLUDED.pending_nonce, next_nonce = EXCLUDED.next_nonce, observed_at = clock_timestamp()`,
		f.network, strings.ToLower(f.family.treasury), pending, next)
}

// The old database's send of the network's last restored payout lands with its nonce not yet buried, so each tick of
// the lane records a drift, with the answer at the confirmed block that shows that nonce taken. The landed send explains
// the drift: it does not hold the accept until it sinks.
func TestADriftALandedSendExplainsDoesNotHoldTheAccept(t *testing.T) {
	f := newRecoveryFixtureOn(t, evmRecovery)
	hold := f.begin(t)
	f.landed(t, evmHash("paid"), strings.ToLower(evmRecovery.destination), "2.5", 21_000_000_000_000, 0)
	f.drifted(t, 8, 7)
	f.nonceAnswered(t, 8)
	testutil.MustExec(t, f.db, `INSERT INTO recovery_send_readings (hold_id, blockchain_id) VALUES (?, ?)`, hold.ID,
		f.network)
	f.scanned(t)
	// It took nonce 7, the old database's highest.
	seven := uint64(7)
	if _, err := f.accept(t, AcceptRecoveryRequest{OldEVMNonces: map[uuid.UUID]*uint64{f.network: &seven}}); err != nil {
		t.Fatalf("the accept with the landed send listed: %v", err)
	}
}

// Before: the old database's send T paid the restored payout and its send X, of a payout requested after the point, was
// still pending (pending 9, next 7). The accept passed, X landed unlisted, and the merchant's request again was paid
// twice once X's nonce sank. Now a drift no landed send explains holds the accept until it lands, where it is recorded,
// or the nodes drop it.
func TestADriftNoLandedSendExplainsHoldsTheAccept(t *testing.T) {
	for _, lands := range []bool{true, false} {
		t.Run(map[bool]string{true: "it lands", false: "the nodes drop it"}[lands], func(t *testing.T) {
			f := newRecoveryFixtureOn(t, evmRecovery)
			paid, later := evmHash("r29m-paid"), evmHash("r29m-requested-after-the-point")
			hold := f.begin(t)
			// T at nonce 7 landed; X at nonce 8 waits in a mempool.
			f.landed(t, paid, strings.ToLower(evmRecovery.destination), "2.5", 21_000_000_000_000, 0)
			f.drifted(t, 9, 7)
			f.nonceAnswered(t, 8)
			f.scanned(t)
			if _, err := paidByAsRuntime(t, f.db, f.payout, paid); err != nil {
				t.Fatalf("end the payout T paid: %v", err)
			}
			// No payout waits on the network now, as in the reviewer's run.
			pending := "still pending (recovery test: pending 9, next 7; TreasuryNonceDrift)"
			requireSaid(t, f.status(t), pending)
			// X took nonce 8, the old database's highest.
			eight := uint64(8)
			stated := AcceptRecoveryRequest{OldEVMNonces: map[uuid.UUID]*uint64{f.network: &eight}}
			_, err := f.accept(t, stated)
			requireSaid(t, requireRecoveryRefusal(t, err, RecoveryNotSettled).Message, pending)
			if lands {
				f.landed(t, later, "0x00000000000000000000000000000000000beef1", "1", 21_000_000_000_000, 0)
				f.nonceAnswered(t, 9)
				f.scanned(t)
				if status := f.status(t); strings.Contains(status, "pending 9, next 7") || !strings.Contains(status, later) {
					t.Fatalf("landed, X is not listed in place of the drift:\n%s", status)
				}
			} else {
				f.drifted(t, 8, 7)
			}
			// The lane's clean reading, once the nonce it adopts has sunk.
			testutil.MustExec(t, f.db, `INSERT INTO recovery_send_readings (hold_id, blockchain_id) VALUES (?, ?)`,
				hold.ID, f.network)
			if !lands {
				// Dropped by the nodes this one reads, X's bytes may still wait in another's mempool.
				_, err := f.accept(t, stated)
				requireSaid(t, requireRecoveryRefusal(t, err, RecoveryOldSendsUnstated).Message,
					"nonce 8 is stated sent", "Only if no node or explorer shows it, state the highest one that was sent")
				// The operator spends nonce 8 by hand, as the restore runbook says.
				f.nonceAnswered(t, 9)
			}
			if _, err := f.accept(t, stated); err != nil {
				t.Fatal(err)
			}
			if got := f.scalar(t, `SELECT count(*)::text FROM treasury_incidents AS incident JOIN chain_transactions AS sent
				ON sent.id = incident.chain_transaction_id WHERE sent.tx_hash = ?`, later); got != map[bool]string{
				true: "1", false: "0"}[lands] {
				t.Fatalf("the accept recorded X %s times", got)
			}
		})
	}
}

// A drift's sends, and the nonces an operator states for the old instance, count landed only on an answer kept at a
// block still canonical and not retired: one a reorg orphaned, or a lower answer at a newer confirmed block
// contradicted, shows no nonce taken, so the old send may still land.
func TestOnlyAnAnswerStillCanonicalAndNotRetiredExplainsADrift(t *testing.T) {
	f := newRecoveryFixtureOn(t, evmRecovery)
	begun, err := BeginRecovery(context.Background(), f.db, BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"})
	if err != nil {
		t.Fatal(err)
	}
	f.drifted(t, 8, 7)
	f.nonceAnswered(t, 8)
	answered := f.position
	holds := func(want bool, state string) {
		t.Helper()
		blockers := f.blockers(t, begun.Hold)
		if strings.Contains(blockers, "still pending (recovery test: pending 8, next 7; TreasuryNonceDrift)") != want {
			t.Fatalf("%s: the accept waits on the drift = %v, want %v:\n%s", state, !want, want, blockers)
		}
		seven := uint64(7)
		_, err := checkOldEVMNonces(f.db, map[uuid.UUID]*uint64{f.network: &seven})
		if want {
			requireRecoveryRefusal(t, err, RecoveryOldSendsUnstated)
		} else if err != nil {
			t.Fatalf("%s: the accept with nonce 7 used on the old instance: %v", state, err)
		}
	}
	holds(false, "an answer kept at a canonical block")
	setStatus := func(status string) {
		testutil.MustExec(t, f.db, `UPDATE chain_blocks SET status = ? WHERE blockchain_id = ? AND position = ?`,
			status, f.network, answered)
	}
	setStatus("orphaned")
	holds(true, "its block orphaned")
	setStatus("canonical")
	testutil.MustExec(t, f.db, `UPDATE evm_nonce_consumption_proofs SET retired_at = now() WHERE blockchain_id = ?`, f.network)
	holds(true, "a lower answer retired it")
}

// A family switched off during the recovery, or off at its point while the old instance ran it after: turned on after
// the accept, its lane would pay a payout the old database paid. While one there is not final, the accept waits for a
// scanner of its network, whatever the family's state; one that waits for approval too.
func TestTheAcceptWaitsForTheScannerOfAFamilySwitchedOffWhileAPayoutThereIsNotFinal(t *testing.T) {
	f := newRecoveryFixture(t)
	hold := f.begin(t)
	testutil.MustExec(t, f.db, `UPDATE chains SET is_active = FALSE
		WHERE id = (SELECT chain_id FROM blockchains WHERE id = ?)`, f.network)
	const behind = "the scanner of reconciliation resolution test (live:tron:canonical:v1) has not yet read"
	requireSaid(t, f.blockers(t, hold), behind, "its family is off")
	waiting := f.awaitingApproval(t, "3")
	f.end(t, f.payout)
	requireSaid(t, f.blockers(t, hold), behind, "its family is off")
	// No live scanner at all where a payout is not final: nothing shows the network read.
	xrpl := xrplNetwork(t, f.db)
	unscanned := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, amount,
		                         destination_type, destination_address, fee_policy, status, requested_by, external_id)
		VALUES (?, ?, ?, 1, 'address', 'rf1BiGeXwwQoi8Z2ueFYTEXSwuJYfV2Jpn', 'normal',
		        'queued', 'recovery-test', gen_random_uuid()::text)`, unscanned, xrpl, nativeAssetID(t, f.db, xrpl))
	testutil.MustExec(t, f.db, `DELETE FROM chain_sync_checkpoints WHERE blockchain_id = ?`, xrpl)
	requireSaid(t, f.blockers(t, hold), "no scanner reads XRPL recovery test, which holds a payout not yet final")
	f.end(t, waiting)
	f.end(t, unscanned)
	// Nothing left to pay on either: a family off, or a network with no scanner, holds nothing.
	if _, err := f.accept(t); err != nil {
		t.Fatalf("the accept with nothing left to pay on the family switched off: %v", err)
	}
}

// A Tron sweep or gas top-up signs for a payout's 60 seconds: with the family on, the accept waits for the
// first 5 minutes alone, as a payout's send does.
func TestATronAcceptWaitsOnlyThePayoutsMargin(t *testing.T) {
	f := newRecoveryFixture(t)
	f.begin(t)
	f.scannedThrough(t, "4 minutes 59 seconds")
	_, err := f.accept(t)
	requireSaid(t, requireRecoveryRefusal(t, err, RecoveryNotSettled).Message,
		"has not yet read the blocks of the first 5 minutes")
	f.scannedThrough(t, "5 minutes 1 second")
	if _, err := f.accept(t); err != nil {
		t.Fatalf("the Tron accept once its scanner read the first 5 minutes, its family on: %v", err)
	}
}

// A node whose block times run ahead names the recovery's first minutes read early: the accept waits for them by the
// database clock too, naming the scanner it waits on.
func TestTheAcceptWaitsTheFirstMinutesByTheDatabaseClockToo(t *testing.T) {
	f := newRecoveryFixture(t)
	f.begin(t)
	testutil.MustExec(t, f.db, `
		UPDATE chain_blocks SET block_time = (SELECT opened_at FROM recovery_holds WHERE accepted_at IS NULL)
		                                     + interval '10 minutes'
		 WHERE id IN (SELECT last_block_id FROM chain_sync_checkpoints)`)
	testutil.MustExec(t, f.db, `
		UPDATE chain_sync_checkpoints SET last_successful_scan_at = clock_timestamp(),
		       node_heads_observed_at = clock_timestamp()`)
	_, err := f.accept(t)
	requireSaid(t, requireRecoveryRefusal(t, err, RecoveryNotSettled).Message,
		"(live:tron:canonical:v1) has not yet read the blocks of the first 5 minutes")
	f.scanned(t)
	if _, err := f.accept(t); err != nil {
		t.Fatalf("the accept once the first minutes passed by the database clock: %v", err)
	}
}

// Fail payout and recovery-begin take the recovery's lock in turn: one that begins beside it is not passed by.
func TestFailPayoutWaitsForARecoveryBegunBesideIt(t *testing.T) {
	f := newRecoveryFixture(t)
	payout := f.overduePayout(t)
	begin := f.db.Begin()
	t.Cleanup(func() { begin.Rollback() })
	testutil.MustExec(t, begin, `SELECT pg_advisory_xact_lock(`+recoveryLock+`)`)
	opened, hold := uuid.New(), uuid.New()
	testutil.MustExec(t, begin, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
		VALUES (?, 'admin_user', 'cli:bob', 'recovery.opened', 'recovery_hold', ?, '{}', now())`, opened, hold.String())
	testutil.MustExec(t, begin, `
		INSERT INTO recovery_holds (id, cause, restored_through, opened_by, open_reason, open_audit_event_id)
		VALUES (?, 'declared', now() - interval '1 minute', 'cli:bob', 'a restore', ?)`, hold, opened)
	done, request := make(chan error, 1), failRequest(t, f.db, payout)
	go func() {
		_, err := FailPayout(context.Background(), f.db, request)
		done <- err
	}()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if got := f.scalar(t, `SELECT count(*)::text FROM pg_stat_activity WHERE datname = current_database()
			AND wait_event_type = 'Lock' AND wait_event = 'advisory'`); got == "1" {
			break
		}
		if len(done) > 0 || time.Now().After(deadline) {
			t.Fatalf("Fail payout never waited for the recovery being opened beside it: %v", <-done)
		}
	}
	if err := begin.Commit().Error; err != nil {
		t.Fatal(err)
	}
	requireDoorRefusal(t, <-done, PayoutApprovalWhileRecover)
}

// Before: the only payout switch also closed the request door, so a planned backup had no state where payouts queue
// and none is sent. Now Hold sends keeps every payout queued, unclaimed and with no attempt spent, until it is released;
// each is audited as the console's person, and each refuses, writing nothing, when the hold is already as asked. A
// restore of a backup taken under the hold keeps it past the recovery's accept, which names it.
func TestAnOperatorsHoldOnPayoutSendsKeepsPayoutsQueuedUntilReleased(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	const reason = "the backup before the deploy"
	door := func(held bool) (PayoutSends, error) {
		request := PayoutSendHoldRequest{Held: held, ConsoleDoor: consoleDoor(t, f.db, payoutSendsConsoleAction,
			"payout_sends", "every network", map[string]any{"held": held, "reason": reason})}
		return asRuntime(t, f.db, func(runtime *gorm.DB) (PayoutSends, error) {
			return SetPayoutSends(ctx, runtime, request)
		})
	}
	audits := func() string {
		return f.scalar(t, `SELECT string_agg(action || ':' || actor_id, ',' ORDER BY occurred_at) FROM audit_events
			WHERE target_type = 'payout_sends' AND action NOT LIKE 'admin_console.%'`)
	}
	_, err := door(false)
	requireDoorRefusal(t, err, PayoutSendsNotHeld)
	hold, err := door(true)
	if err != nil || !hold.Held || *hold.By != "owner@example.test" || *hold.Reason != reason || hold.Queued != 1 {
		t.Fatalf("hold = %+v, %v", hold, err)
	}
	if lease, err := f.claim(t); !errors.Is(err, outbound.ErrNoWork) {
		t.Fatalf("the lane claimed %s while payout sends are held: %v", lease.WithdrawalID, err)
	}
	if got := f.scalar(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`, f.payout); got != "queued/0" {
		t.Fatalf("the held payout is %s, want queued with no attempt spent", got)
	}
	_, err = door(true)
	requireDoorRefusal(t, err, PayoutSendsAlreadyHeld)
	if !strings.Contains(err.Error(), "by owner@example.test (the backup before the deploy)") {
		t.Fatalf("the second hold does not name the first: %v", err)
	}
	// A backup taken under the hold restores with it: the recovery's accept and recovery-status name it, and payouts
	// still wait for the release.
	f.begin(t)
	f.scanned(t)
	terminal := func(args ...string) string {
		out, err := asRuntime(t, f.db, func(runtime *gorm.DB) (string, error) {
			var out strings.Builder
			err := Run(ctx, runtime, Dependencies{}, &out, args)
			return out.String(), err
		})
		if err != nil {
			t.Fatalf("%s: %v\n%s", args[0], err, out)
		}
		return out
	}
	named := "by owner@example.test (the backup before the deploy): no payout, sweep or gas top-up goes out until the " +
		"hold is released on the console's Payouts page"
	if out := terminal("recovery-accept", "-operator", "alice", "-reason", "done"); !strings.Contains(out, named) ||
		strings.Contains(out, "sweeps and deposit addresses resume") {
		t.Fatalf("the accept does not name the hold on payout sends:\n%s", out)
	}
	if out := terminal("recovery-status"); !strings.Contains(out, named) ||
		!strings.Contains(out, "No recovery is open; deposit addresses run.") {
		t.Fatalf("recovery-status after the accept:\n%s", out)
	}
	if err := f.approve(t, f.payout); err != nil {
		t.Fatal(err)
	}
	if lease, err := f.claim(t); !errors.Is(err, outbound.ErrNoWork) {
		t.Fatalf("the lane claimed %s after the accept while payout sends are held: %v", lease.WithdrawalID, err)
	}
	if released, err := door(false); err != nil || released.Held || released.By != nil || released.Queued != 1 {
		t.Fatalf("release = %+v, %v", released, err)
	}
	if out := terminal("recovery-status"); strings.Contains(out, "Payout sends are held") ||
		!strings.Contains(out, "No recovery is open; payouts, sweeps and deposit addresses run.") {
		t.Fatalf("recovery-status after the release:\n%s", out)
	}
	if lease, err := f.claim(t); err != nil || lease.WithdrawalID != f.payout {
		t.Fatalf("after the release the lane claims %v: %v", lease.WithdrawalID, err)
	}
	if got := audits(); got != "payout_sends.held:owner@example.test,payout_sends.released:owner@example.test" {
		t.Fatalf("the doors recorded %s", got)
	}
}

func TestRecoveryStatusNamesWhomATransferWithNoOneRecipientPaid(t *testing.T) {
	f := newRecoveryFixture(t)
	transfer := f.landed(t, paidHash, recoveryDestination, "2.5", 1100000, 0)
	testutil.MustExec(t, f.db, `UPDATE chain_transactions SET recipient_address = NULL WHERE id = ?`, transfer)
	f.begin(t)
	status := f.status(t)
	listed := ""
	for line := range strings.SplitSeq(status, "\n") {
		if strings.Contains(line, paidHash) && strings.Contains(line, " moved ") {
			listed = line
		}
	}
	if !strings.HasSuffix(listed, " to "+recoveryDestination) {
		t.Fatalf("recovery-status does not name whom the transfer paid: %q\n%s", listed, status)
	}
}

// Only the treasury's debits the restored database has no record of: not its own signed payout landing after the
// point, a sweep into the treasury, or a transfer between other addresses.
func TestRecoveryListsOnlyTheTreasuryDebitsTheRestoredDatabaseDidNotKnow(t *testing.T) {
	f := newRecoveryFixture(t)
	// Signed before the point, so the restored database holds its intent.
	lease, err := f.claim(t)
	if err != nil || lease.WithdrawalID != f.payout {
		t.Fatalf("claim = %+v, %v", lease, err)
	}
	testutil.MustExec(t, f.db, `
		INSERT INTO signed_transaction_intents (
			id, withdrawal_id, blockchain_id, chain_asset_id, signing_generation, withdrawal_fencing_token, protocol,
			protocol_identity, tx_hash, signed_transaction_bytes, signed_transaction_sha256,
			signer_key_reference, signed_by, signed_at, tron_expiration
		) VALUES (gen_random_uuid(), ?, ?, ?, 1, ?, 'tron', '{}', ?, '\x01'::bytea, sha256('\x01'::bytea),
		          'recovery-test', 'recovery-test-lane', now(), now())`,
		f.payout, f.network, f.native, lease.FencingToken, knownHash)
	f.landed(t, knownHash, recoveryDestination, "2.5", 1100000, 0)
	const deposit = "TLsV52sRDL79HXGGm9yzwKibb6BeruhUzy"
	f.landedFrom(t, deposit, sweptHash, recoveryTreasury, "7", 1100000, 0)
	f.landedFrom(t, deposit, othersHash, recoveryDestination, "1", 1100000, 0)
	f.landed(t, paidHash, deposit, "3", 1100000, 0)
	f.begin(t)
	status := f.status(t)
	listed := status[strings.Index(status, "did not know ("):strings.Index(status,
		"Payouts recovery-accept sends")]
	if !strings.Contains(listed, paidHash) {
		t.Fatalf("the unknown treasury debit is not listed:\n%s", listed)
	}
	for _, hash := range []string{knownHash, sweptHash, othersHash} {
		if strings.Contains(listed, hash) {
			t.Errorf("%s is listed as a transfer the restored database did not know:\n%s", hash, listed)
		}
	}
}

// recovery-status names a deposit address's spend no sweep of ours signed: a sweep is a withdrawal, and its intent
// names its transaction as a payout's does.
func TestRecoveryStatusNamesOnlyTheDepositSpendsNoSweepOfOursSigned(t *testing.T) {
	f := newRecoveryFixture(t)
	const deposit, oursHash, theirsHash = "TLsV52sRDL79HXGGm9yzwKibb6BeruhUzy", sweptHash, othersHash
	wallet := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
		VALUES (?, ?, (SELECT id FROM wallet_meta WHERE blockchain_id = ?), 7, 'm/44h/195h/0h/0/7')`,
		wallet, deposit, f.network)
	testutil.MustExec(t, f.db, `
		INSERT INTO deposit_wallets (id, blockchain_id, wallet_id, external_id,
		    actual_address_type, address, status, requested_by)
		VALUES (?, ?, ?, 'recovery-spends', 'default', ?, 'active', 'recovery test')`,
		wallet, f.network, wallet, deposit)
	sweep := uuid.New()
	testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, kind, source_wallet_id, source_address,
				max_fee_atomic, amount, destination_type, destination_address, fee_policy, status,
				next_attempt_at, tx_hash, broadcast_at, requested_by)
			VALUES (?, ?, ?, 'sweep', ?, ?, 1100000, 7, 'address', ?, 'normal', 'broadcast', NULL, ?, now(),
			        'recovery-test')`,
			sweep, f.network, f.native, wallet, deposit, recoveryTreasury, oursHash)
	})
	testutil.WithTriggersDisabled(t, f.db, "signed_transaction_intents", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO signed_transaction_intents (
				id, withdrawal_id, blockchain_id, chain_asset_id, signing_generation, withdrawal_fencing_token,
				protocol, protocol_identity, tx_hash, signed_transaction_bytes, signed_transaction_sha256,
				signer_key_reference, signed_by, signed_at, tron_expiration
			) VALUES (gen_random_uuid(), ?, ?, ?, 1, 1, 'tron', '{}', ?, '\x02'::bytea, sha256('\x02'::bytea),
			          'recovery-test', 'recovery-test-lane', now(), now())`, sweep, f.network, f.native, oursHash)
	})
	f.landedFrom(t, deposit, oursHash, recoveryTreasury, "7", 1100000, 0)
	f.landedFrom(t, deposit, theirsHash, recoveryDestination, "1", 1100000, 0)
	f.begin(t)
	status := f.status(t)
	_, listed, found := strings.Cut(status, "Deposit addresses spent by a transaction no sweep here names")
	if !found || !strings.Contains(listed, theirsHash) {
		t.Fatalf("the deposit address's spend no sweep of ours signed is not named:\n%s", status)
	}
	if strings.Contains(listed, oursHash) {
		t.Fatalf("the sweep's own transaction is named as one no sweep here names:\n%s", listed)
	}
}

func xrplNetwork(t *testing.T, db *gorm.DB) uuid.UUID {
	t.Helper()
	coinID, chainID := uuid.New(), uuid.New()
	blockchainID := uuid.New()
	suffix := blockchainID.String()[:8]
	testutil.MustExec(t, db, `
		INSERT INTO coins (id, code, name, symbol)
		VALUES (?, ?, 'XRP', 'XRP')`, coinID, "xrp-"+suffix)
	testutil.MustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'XRPL', 'XRP', ?, true)`, chainID, "xrpl-"+suffix, coinID)
	testutil.MustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'XRPL recovery test', 'XRP', 'testnet')`, blockchainID, chainID)

	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "xrpl", Reference: "1",
		NativeDecimals: 6, RequiredConfirmations: 1,
		ProvisioningReason: "xrpl recovery test", VerificationSource: "test",
	}}, "xrpl-recovery-test"); err != nil {
		t.Fatalf("provision the canonical XRPL configuration: %v", err)
	}

	hash := "0x" + strings.Repeat("ab", 32)
	blockID := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, created_at, updated_at
		) VALUES (?, ?, 1, ?, repeat('0', 64), now(), 'canonical', now(), now())`,
		blockID, blockchainID, hash)
	testutil.MustExec(t, db, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, allowlist_revision, version, next_position,
			last_block_id, last_block_hash, observed_position, observed_hash,
			node_heads_observed_at, last_successful_scan_at, scanner_stale,
			scanner_lag, created_at, updated_at
		) VALUES (?, ?, 'live:xrpl:canonical:v1', 1, 1, 2, ?, ?, 1, ?, now(), now(),
			false, 0, now(), now())`,
		uuid.New(), blockchainID, blockID, hash, hash)
	return blockchainID
}
