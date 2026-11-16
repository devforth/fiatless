package ops

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/outbound"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"
	"fiatless/internal/withdrawalreaper"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

const (
	recoveryTreasury    = "TLa2f6VPqDgRE67v1736s7bJ8Ray5wYjU7"
	recoveryDestination = "TQ5NMqJjhpQGK7YJbESKtNCo86PJ89ujio"
	recoveryMainWallet  = "recovery-main-wallet"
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

// A network as the restored database holds it: a funded project, a healthy scanner, a treasury and a queued payout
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
		network, native = seedEVMRecoveryNetwork(t, db)
	}
	path := fmt.Sprintf("m/44'/%d'/0'/0/0", family.coinType)
	testutil.MustExec(t, db, `
		INSERT INTO chain_signer_bindings (
			blockchain_id, signer_profile, derivation_scheme, coin_type, main_address, main_derivation_path,
			activated_at, created_by, change_reason, created_at
		) VALUES (?, ?, 'bip44', ?, ?, ?, now(), 'recovery-test', 'test', now())`,
		network, family.profile, family.coinType, family.treasury, path)
	metaID := uuid.New()
	testutil.MustExec(t, db, `INSERT INTO wallet_meta (id, main_wallet, blockchain_id, last_index) VALUES (?, ?, ?, 3)`,
		metaID, recoveryMainWallet, network)
	testutil.MustExec(t, db, `INSERT INTO wallets (id, address, meta_id, index, derivation_path) VALUES (?, ?, ?, 0, ?)`,
		uuid.New(), family.treasury, metaID, path)
	account, audit := uuid.New(), uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO project_asset_accounts (id, blockchain_id, chain_asset_id, status, metadata)
		VALUES (?, ?, ?, 'active', '{"recovery_test":true}'::jsonb)`, account, network, native)
	testutil.MustExec(t, db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at, created_at)
		VALUES (?, 'system', 'recovery-test', 'balance.seed', 'project_asset_account', ?, '{}'::jsonb, now(), now())`,
		audit, account.String())
	testutil.MustExec(t, db, `
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, blockchain_id, chain_asset_id, direction, amount, raw_amount, role,
			source_type, audit_event_id, created_by, effective_at, created_at
		) VALUES (?, ?, ?, ?, 'credit', 100, '100', 'adjustment', 'operator_adjustment', ?, 'recovery-test', now(), now())`,
		uuid.New(), account, network, native, audit)
	block := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status, finality)
		VALUES (?, ?, 1, 'recovery-block-1', 'recovery-block-0', now(), 'canonical', 'finalized')`, block, network)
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
			id, blockchain_id, chain_asset_id, allowlist_revision, source, amount, raw_amount, destination_type,
			destination_address, fee_policy, status, requested_by
		) VALUES (?, ?, ?, 1, 'treasury', 2.5, '2.5', 'address', ?, 'normal', 'queued', 'recovery-test')`,
		payout, network, native, family.destination)
	lane, err := outbound.NewStore(db, outbound.Lane{
		Name: "tron", Namespace: "tron", Protocol: "tron", Serializer: "tron-protobuf-v1",
	})
	if err != nil {
		t.Fatal(err)
	}
	return &recoveryFixture{db: db, family: family, network: network, native: native, payout: payout, lane: lane,
		position: 1}
}

// A provisioned EVM network; returns it and its native asset.
func seedEVMRecoveryNetwork(t *testing.T, db *gorm.DB) (uuid.UUID, uuid.UUID) {
	t.Helper()
	coinID, chainID, network := uuid.New(), uuid.New(), uuid.New()
	suffix := network.String()[:8]
	testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol, is_active) VALUES (?, ?, 'Ether', 'ETH', true)`,
		coinID, "eth-"+suffix)
	testutil.MustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active) VALUES (?, ?, 'Ethereum', 'ETH', ?, true)`,
		chainID, "eip155-"+suffix, coinID)
	testutil.MustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network) VALUES (?, ?, 'recovery test', 'ETH', 'testnet')`,
		network, chainID)
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: network, Namespace: "eip155", Reference: "11155111", NativeDecimals: 18,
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
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status, finality)
		VALUES (?, ?, ?, ?, 'recovery-parent', now(), 'canonical', 'finalized')`, block, f.network, f.position, blockHash)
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
			sender_address, recipient_address, fee, raw_fee, effective_policy_id, effective_policy_version,
			confirmation_mode, required_confirmation_count, current_confirmation_count, remaining_confirmation_count,
			progress_percent, confirmed_at, confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, 'confirmed', true, ?, ?, ?::numeric, ?, ?, ?, 'count', ?, ?, 0, 100,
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

// Every scanner, healthy, has read a block made this long after the open recovery opened.
func (f *recoveryFixture) scannedThrough(t *testing.T, after string) {
	t.Helper()
	testutil.MustExec(t, f.db, `
		UPDATE chain_blocks SET block_time = (SELECT opened_at FROM recovery_holds WHERE accepted_at IS NULL)
		                                     + ?::interval
		 WHERE id IN (SELECT last_block_id FROM chain_sync_checkpoints)`, after)
	testutil.MustExec(t, f.db, `
		UPDATE chain_sync_checkpoints SET last_successful_scan_at = clock_timestamp(),
		       node_heads_observed_at = clock_timestamp()`)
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

// Before: a restored database queued a payout its old self had already paid, and the lane paid it again. Now a
// restore holds every claim; recovery-match-payout settles the payout on the transfer that paid it, once.
func TestARestoredPayoutTheChainShowsPaidIsSettledOnItsTransferAndNeverSentAgain(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	transfer := f.landed(t, paidHash, recoveryDestination, "2.5", 1100000, 0)
	f.restore(t)

	// The reproduction: the restored payout must not be claimed, before the api even restarts.
	if lease, err := f.claim(t); !errors.Is(err, outbound.ErrNoWork) {
		t.Fatalf("the lane claimed restored payout %s while the database is not the one it recorded: %v",
			lease.WithdrawalID, err)
	}
	hold, err := asRuntime(t, f.db, func(runtime *gorm.DB) (*RecoveryHold, error) {
		return GuardDatabaseIdentity(ctx, runtime)
	})
	if err != nil || hold == nil || hold.Cause != RecoveryCauseIdentityChanged || hold.OpenedBy != "fiatless:startup" {
		t.Fatalf("the startup guard opened %+v (%v), want a hold for the changed database", hold, err)
	}
	if got := f.scalar(t, `SELECT public.recovery_hold_open()::text`); got != "true" {
		t.Fatalf("recovery_hold_open() = %s with the hold open", got)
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

	var status strings.Builder
	if err := PrintRecoveryStatus(ctx, f.db, &status); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{paidHash, "moved -3.6 trx", "pays restored payout " + f.payout.String(),
		"recovery-match-payout -withdrawal " + f.payout.String() + " -tx " + paidHash, "no floor yet",
		"has not yet read the blocks of the first 5 minutes after the recovery opened"} {
		if !strings.Contains(status.String(), want) {
			t.Errorf("recovery-status lacks %q:\n%s", want, status.String())
		}
	}
	_, err = asRuntime(t, f.db, func(runtime *gorm.DB) (RecoveryHold, error) {
		accepted, _, err := AcceptRecovery(ctx, runtime, AcceptRecoveryRequest{Operator: "alice", Reason: "too early"})
		return accepted, err
	})
	refusal := requireRecoveryRefusal(t, err, RecoveryNotSettled)
	for _, want := range []string{"has not yet read the blocks", "1 treasury transfer(s)", "no deposit index floor"} {
		if !strings.Contains(refusal.Message, want) {
			t.Errorf("the accept refusal lacks %q: %s", want, refusal.Message)
		}
	}

	matched, err := asRuntime(t, f.db, func(runtime *gorm.DB) (MatchedPayout, error) {
		return MatchRecoveredPayout(ctx, runtime, MatchRecoveredPayoutRequest{
			WithdrawalID: f.payout, TxHash: paidHash, Operator: "alice", Reason: "the old database shows it sent",
		})
	})
	if err != nil || matched.TransactionID != transfer || matched.TxHash != paidHash {
		t.Fatalf("match = %+v, %v", matched, err)
	}
	if got := f.scalar(t, `
		SELECT w.status || ' ' || w.tx_hash || ' ' || (w.chain_transaction_id = ?)::text || ' ' ||
		       (SELECT string_agg(p.role || '=' || trim_scale(p.amount)::text, ',' ORDER BY p.role)
		          FROM project_asset_postings AS p WHERE p.withdrawal_id = w.id) || ' ' ||
		       (SELECT string_agg(r.purpose || '=' || r.status, ',' ORDER BY r.purpose)
		          FROM withdrawal_reservations AS r WHERE r.withdrawal_id = w.id) || ' ' ||
		       (SELECT string_agg(e.event_type, ',' ORDER BY e.occurred_at)
		          FROM outbox_events AS e WHERE e.aggregate_id = w.id::text)
		  FROM withdrawals AS w WHERE w.id = ?`, transfer, f.payout); got !=
		"confirmed "+paidHash+" true network_fee=1.1,principal=2.5 network_fee=consumed,principal=consumed "+
			"withdrawal.queued,withdrawal.signing,withdrawal.broadcast,withdrawal.confirming,withdrawal.confirmed" {
		t.Fatalf("the matched payout is %s", got)
	}
	if got := f.scalar(t, `SELECT decision || ' ' || withdrawal_id FROM recovery_outflow_decisions
		WHERE chain_transaction_id = ?`, transfer); got != "payout "+f.payout.String() {
		t.Fatalf("the decision is %s", got)
	}
	if got := f.scalar(t, `SELECT actor_type || ' ' || actor_id FROM audit_events WHERE id = ?`,
		matched.AuditEventID); got != "admin_user cli:alice" {
		t.Fatalf("the match was audited as %s", got)
	}
	// Decided once: a second match of either is refused.
	_, err = MatchRecoveredPayout(ctx, f.db, MatchRecoveredPayoutRequest{
		WithdrawalID: f.payout, TxHash: paidHash, Operator: "alice", Reason: "again"})
	requireRecoveryRefusal(t, err, RecoveryPayoutNotQueued)

	floor, err := asRuntime(t, f.db, func(runtime *gorm.DB) (RecoveryIndexFloor, error) {
		return SetRecoveryIndexFloor(ctx, runtime, SetRecoveryIndexFloorRequest{
			BlockchainID: f.network, Index: 9, Operator: "alice", Reason: "the logs show index 9 issued"})
	})
	if err != nil || floor.RestoredLastIndex != 3 || floor.IndexFloor != 9 {
		t.Fatalf("floor = %+v, %v", floor, err)
	}
	// A failover during the recovery: the accept takes the cluster serving now.
	f.restore(t)
	f.scanned(t)
	accepted, err := asRuntime(t, f.db, func(runtime *gorm.DB) (RecoveryHold, error) {
		accepted, _, err := AcceptRecovery(ctx, runtime, AcceptRecoveryRequest{Operator: "alice", Reason: "matched"})
		return accepted, err
	})
	if err != nil || accepted.ID != hold.ID {
		t.Fatalf("accept = %+v, %v", accepted, err)
	}
	if got := f.scalar(t, `SELECT public.recovery_hold_open()::text`); got != "false" {
		t.Fatalf("recovery_hold_open() = %s after the accept", got)
	}
	if lease, err := f.claim(t); !errors.Is(err, outbound.ErrNoWork) {
		t.Fatalf("the lane claimed %s after the accept: the matched payout would be sent again", lease.WithdrawalID)
	}
	index, err := repositories.NewRepositories(f.db).WalletMeta.IncrementLastIndex(ctx, f.network, recoveryMainWallet)
	if err != nil || index != 10 {
		t.Fatalf("the next deposit index is %d (%v), want 10: above the floor", index, err)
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

func TestTheStartupGuardRecordsTheClusterAndOpensOneRecoveryWhenItChanges(t *testing.T) {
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
	f.restore(t)
	if again := guard(); again == nil || again.ID != opened.ID {
		t.Fatalf("a second change during the recovery opened %+v, want the one open", again)
	}
	if got := f.scalar(t, `SELECT count(*)::text FROM recovery_holds`); got != "1" {
		t.Fatalf("%s holds exist", got)
	}
	if got := f.scalar(t, `SELECT count(*)::text FROM audit_events WHERE action = 'recovery.opened'
		AND actor_type = 'system' AND actor_id = 'fiatless:startup'`); got != "1" {
		t.Fatalf("%s audit rows record the opening", got)
	}
}

func TestRecoveryBeginOpensOnceAndOnlyWidens(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	begin := func(point time.Time) (BegunRecovery, error) {
		return asRuntime(t, f.db, func(runtime *gorm.DB) (BegunRecovery, error) {
			return BeginRecovery(ctx, runtime, BeginRecoveryRequest{
				RecoveryPoint: point, Operator: "bob", Reason: "restored from the 09:00 recovery point"})
		})
	}
	point := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	if _, err := begin(time.Now().Add(time.Hour)); !errors.Is(err, ErrInvalidRecovery) {
		t.Fatalf("a future point = %v", err)
	}
	begun, err := begin(point)
	if err != nil || begun.Widened || begun.Hold.Cause != RecoveryCauseDeclared ||
		!begun.Hold.RestoredThrough.Equal(point) || begun.Hold.OpenedBy != "cli:bob" {
		t.Fatalf("begin = %+v, %v", begun, err)
	}
	_, err = begin(point.Add(time.Minute))
	requireRecoveryRefusal(t, err, RecoveryAlreadyOpen)
	widened, err := begin(point.Add(-time.Minute))
	if err != nil || !widened.Widened || widened.Hold.ID != begun.Hold.ID ||
		!widened.Hold.RestoredThrough.Equal(point.Add(-time.Minute)) {
		t.Fatalf("widen = %+v, %v", widened, err)
	}
	if got := f.scalar(t, `SELECT public.recovery_hold_open()::text`); got != "true" {
		t.Fatalf("recovery_hold_open() = %s", got)
	}
}

func TestTheRecoveryDoorsRefuseWhatTheyCannotProve(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	match := func(payout uuid.UUID, txHash string) error {
		_, err := MatchRecoveredPayout(ctx, f.db, MatchRecoveredPayoutRequest{
			WithdrawalID: payout, TxHash: txHash, Operator: "alice", Reason: "checked"})
		return err
	}
	requireRecoveryRefusal(t, match(f.payout, paidHash), RecoveryNotOpen)
	if _, err := BeginRecovery(ctx, f.db, BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"}); err != nil {
		t.Fatal(err)
	}
	requireRecoveryRefusal(t, match(f.payout, paidHash), RecoveryTransferNotFound)
	f.landed(t, otherHash, "TLsV52sRDL79HXGGm9yzwKibb6BeruhUzy", "2.5", 1100000, 0)
	requireRecoveryRefusal(t, match(f.payout, otherHash), RecoveryPayoutNotPaid)
	old := "cc33000000000000000000000000000000000000000000000000000000000003"
	f.landed(t, old, recoveryDestination, "2.5", 1100000, 2*time.Hour)
	requireRecoveryRefusal(t, match(f.payout, old), RecoveryTransferNotUnknown)
	pending := "dd44000000000000000000000000000000000000000000000000000000000004"
	testutil.MustExec(t, f.db, `UPDATE chain_transactions SET state = 'detected', current_confirmation_count = 0,
		remaining_confirmation_count = required_confirmation_count, progress_percent = 0, confirmed_at = NULL
		WHERE id = ?`, f.landed(t, pending, recoveryDestination, "2.5", 1100000, 0))
	requireRecoveryRefusal(t, match(f.payout, pending), RecoveryTransferPending)

	xrpl, _ := xrplNetwork(t, f.db)
	foreign := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, allowlist_revision, source, amount, raw_amount,
		                         destination_type, destination_address, fee_policy, status, requested_by)
		VALUES (?, ?, ?, 1, 'treasury', 1, '1', 'address', 'rf1BiGeXwwQoi8Z2ueFYTEXSwuJYfV2Jpn', 'normal',
		        'queued', 'recovery-test')`, foreign, xrpl, nativeAssetID(t, f.db, xrpl))

	paid := f.landed(t, paidHash, recoveryDestination, "2.5", 1100000, 0)
	// Every family is matched, each on its own network: a Tron transfer pays no XRPL payout.
	requireRecoveryRefusal(t, match(foreign, paidHash), RecoveryTransferNotFound)
	_, err := RecordRecoveredOutflow(ctx, f.db, RecordRecoveredOutflowRequest{
		BlockchainID: f.network, TxHash: paidHash, Operator: "alice", Reason: "a payout requested after the point"})
	if refusal := requireRecoveryRefusal(t, err, RecoveryTransferPaysPayout); !strings.Contains(
		refusal.Message, f.payout.String()) {
		t.Fatalf("the refusal names no payout: %s", refusal.Message)
	}
	recorded, err := asRuntime(t, f.db, func(runtime *gorm.DB) (RecordedOutflow, error) {
		return RecordRecoveredOutflow(ctx, runtime, RecordRecoveredOutflowRequest{
			BlockchainID: f.network, TxHash: paidHash, PaysNoRestoredPayout: true, Operator: "alice",
			Reason: "the merchant's later request with the same destination"})
	})
	if err != nil || recorded.TransactionID != paid || len(recorded.Moved) != 1 ||
		!strings.HasPrefix(recorded.Moved[0], "-3.6 trx-") {
		t.Fatalf("record = %+v, %v", recorded, err)
	}
	if got := f.scalar(t, `
		SELECT COALESCE(string_agg(incident.kind || ' ' || trim_scale(incident.amount)::text, ','), 'none')
		  FROM treasury_incidents AS incident WHERE incident.chain_transaction_id = ?`, paid); got !=
		"outside_outflow -3.6" {
		t.Fatalf("the incidents are %s", got)
	}
	requireRecoveryRefusal(t, match(f.payout, paidHash), RecoveryTransferNotUnknown)

	testutil.MustExec(t, f.db, `UPDATE withdrawals SET status = 'failed', failure_code = 'failed_by_operator',
		failure_message = 'test', failure_retryable = false, next_attempt_at = NULL, completed_at = now()
		WHERE id = ?`, f.payout)
	requireRecoveryRefusal(t, match(f.payout, otherHash), RecoveryPayoutNotQueued)

	floor := func(network uuid.UUID, index int64) error {
		_, err := SetRecoveryIndexFloor(ctx, f.db, SetRecoveryIndexFloorRequest{
			BlockchainID: network, Index: index, Operator: "alice", Reason: "the logs"})
		return err
	}
	requireRecoveryRefusal(t, floor(f.network, 2), RecoveryFloorBelow)
	requireRecoveryRefusal(t, floor(xrpl, 5), RecoveryNoDepositAddresses)
	if err := floor(f.network, 3); err != nil {
		t.Fatalf("a floor at what the database issued (nothing after the point): %v", err)
	}
	if err := floor(f.network, 20); err != nil {
		t.Fatal(err)
	}
	requireRecoveryRefusal(t, floor(f.network, 19), RecoveryFloorBelow)
	if got := f.scalar(t, `SELECT restored_last_index || '/' || index_floor || '/' ||
		(SELECT last_index FROM wallet_meta WHERE blockchain_id = ?) FROM recovery_index_floors`, f.network); got !=
		"3/20/20" {
		t.Fatalf("the floor is %s", got)
	}

	testutil.MustExec(t, f.db, `
		INSERT INTO evm_treasury_nonce_drifts (blockchain_id, address, pending_nonce, next_nonce)
		VALUES (?, '0x00000000000000000000000000000000000000aa', 7, 5)`, f.network)
	// Past the opening but inside the send windows: a transfer the old database signed may land yet.
	f.scannedThrough(t, "4 minutes 59 seconds")
	_, _, err = AcceptRecovery(ctx, f.db, AcceptRecoveryRequest{Operator: "alice", Reason: "done"})
	if refusal := requireRecoveryRefusal(t, err, RecoveryNotSettled); !strings.Contains(
		refusal.Message, "has not yet read the blocks") {
		t.Fatalf("the accept refusal lets a scanner inside the send windows pass: %s", refusal.Message)
	}
	f.scanned(t)
	_, _, err = AcceptRecovery(ctx, f.db, AcceptRecoveryRequest{Operator: "alice", Reason: "done"})
	refusal := requireRecoveryRefusal(t, err, RecoveryNotSettled)
	for _, want := range []string{"pending 7, next 5", "treasury transfer(s)"} {
		if !strings.Contains(refusal.Message, want) {
			t.Errorf("the accept refusal lacks %q: %s", want, refusal.Message)
		}
	}
	if strings.Contains(refusal.Message, "has not yet read the blocks") || strings.Contains(refusal.Message, "floor") {
		t.Errorf("the accept refusal names what is done: %s", refusal.Message)
	}
}

// PD-6: with no wallets row holding the treasury no incident can be raised, so recovery-record-outflow refuses by name
// and records nothing, its decision and audit row included: the transfer stays undecided and keeps the recovery open.
func TestRecordingAnOutflowNoTreasuryWalletRowNamesIsRefused(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	if _, err := BeginRecovery(ctx, f.db, BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"}); err != nil {
		t.Fatal(err)
	}
	sent := f.landed(t, otherHash, "TLsV52sRDL79HXGGm9yzwKibb6BeruhUzy", "2.5", 1100000, 0)
	testutil.MustExec(t, f.db, `DELETE FROM wallets WHERE index = 0
		AND meta_id IN (SELECT id FROM wallet_meta WHERE blockchain_id = ?)`, f.network)
	_, err := asRuntime(t, f.db, func(runtime *gorm.DB) (RecordedOutflow, error) {
		return RecordRecoveredOutflow(ctx, runtime, RecordRecoveredOutflowRequest{
			BlockchainID: f.network, TxHash: otherHash, Operator: "alice", Reason: "a send by hand"})
	})
	refusal := requireRecoveryRefusal(t, err, RecoveryTreasuryUnrecorded)
	if !strings.Contains(refusal.Message, otherHash) || !strings.Contains(refusal.Message, f.network.String()) ||
		!strings.Contains(refusal.Message, "recreate the api with the network configured") {
		t.Fatalf("the refusal names neither the transaction, the network nor the next step: %s", refusal.Message)
	}
	if got := f.scalar(t, `
		SELECT (SELECT count(*) FROM recovery_outflow_decisions WHERE chain_transaction_id = ?) || '/' ||
		       (SELECT count(*) FROM audit_events WHERE action = 'treasury.recovery_outflow_recorded')`, sent); got != "0/0" {
		t.Fatalf("decisions/audit rows = %s, want nothing recorded", got)
	}
}

// A free transfer (Tron's staked bandwidth) charged no fee: the principal alone posts.
func TestAFreeTransferSettlesThePrincipalAlone(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	f.landed(t, paidHash, recoveryDestination, "2.5", 0, 0)
	if _, err := BeginRecovery(ctx, f.db, BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"}); err != nil {
		t.Fatal(err)
	}
	if _, err := MatchRecoveredPayout(ctx, f.db, MatchRecoveredPayoutRequest{
		WithdrawalID: f.payout, TxHash: paidHash, Operator: "alice", Reason: "checked"}); err != nil {
		t.Fatal(err)
	}
	if got := f.scalar(t, `
		SELECT w.status || ' ' || (SELECT string_agg(p.role || '=' || trim_scale(p.amount)::text, ',')
		                             FROM project_asset_postings AS p WHERE p.withdrawal_id = w.id) || ' ' ||
		       (SELECT string_agg(r.purpose || '=' || r.status, ',') FROM withdrawal_reservations AS r
		         WHERE r.withdrawal_id = w.id)
		  FROM withdrawals AS w WHERE w.id = ?`, f.payout); got != "confirmed principal=2.5 principal=consumed" {
		t.Fatalf("the free payout settled as %s", got)
	}
}

// A recovery declared after the api had read and posted the transfer as the treasury's own movement: settling the
// payout on it would post the money twice.
func TestAPayoutIsNotSettledOnATransferTheLedgerPosted(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	transfer := f.landed(t, paidHash, recoveryDestination, "2.5", 1100000, 0)
	testutil.MustExec(t, f.db, `
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, blockchain_id, chain_asset_id, direction, amount, raw_amount, role,
			source_type, chain_effect_id, created_by, effective_at, created_at)
		SELECT gen_random_uuid(), account.id, effect.blockchain_id, effect.chain_asset_id, 'debit', 2.5, '2.5',
		       'chain_effect', 'chain_effect', effect.id, 'recovery-test', now(), now()
		  FROM chain_effects AS effect
		  JOIN chain_events AS event ON event.id = effect.event_id
		  JOIN project_asset_accounts AS account
		    ON account.blockchain_id = effect.blockchain_id AND account.chain_asset_id = effect.chain_asset_id
		 WHERE event.chain_transaction_id = ? AND effect.address = ? AND effect.kind = 'balance_delta'`,
		transfer, recoveryTreasury)
	if _, err := BeginRecovery(ctx, f.db, BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"}); err != nil {
		t.Fatal(err)
	}
	_, err := MatchRecoveredPayout(ctx, f.db, MatchRecoveredPayoutRequest{
		WithdrawalID: f.payout, TxHash: paidHash, Operator: "alice", Reason: "checked"})
	requireRecoveryRefusal(t, err, RecoveryTransferPosted)
	if got := f.scalar(t, `SELECT status || '/' || attempt_count || '/' ||
		(SELECT count(*) FROM recovery_outflow_decisions) FROM withdrawals WHERE id = ?`, f.payout); got != "queued/0/0" {
		t.Fatalf("the refused match left the payout %s", got)
	}
}

// Before: a payout to one of our own customer addresses was refused as posted twice once the confirmation had posted
// that address's credit, which it does beside any settlement, and the recovery stayed open for an engineer.
func TestAPayoutToOurOwnCustomerAddressIsMatchedThoughItsCreditPosted(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	transfer := f.landed(t, paidHash, recoveryDestination, "2.5", 1100000, 0)
	testutil.MustExec(t, f.db, `
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, blockchain_id, chain_asset_id, direction, amount, raw_amount, role,
			source_type, chain_effect_id, created_by, effective_at, created_at)
		SELECT gen_random_uuid(), account.id, effect.blockchain_id, effect.chain_asset_id, 'credit', 2.5, '2.5',
		       'chain_effect', 'chain_effect', effect.id, 'recovery-test', now(), now()
		  FROM chain_effects AS effect
		  JOIN chain_events AS event ON event.id = effect.event_id
		  JOIN project_asset_accounts AS account
		    ON account.blockchain_id = effect.blockchain_id AND account.chain_asset_id = effect.chain_asset_id
		 WHERE event.chain_transaction_id = ? AND effect.address = ? AND effect.kind = 'balance_delta'`,
		transfer, recoveryDestination)
	if _, err := BeginRecovery(ctx, f.db, BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"}); err != nil {
		t.Fatal(err)
	}
	if _, err := asRuntime(t, f.db, func(runtime *gorm.DB) (MatchedPayout, error) {
		return MatchRecoveredPayout(ctx, runtime, MatchRecoveredPayoutRequest{
			WithdrawalID: f.payout, TxHash: paidHash, Operator: "alice", Reason: "checked"})
	}); err != nil {
		t.Fatalf("match a payout whose customer credit posted: %v", err)
	}
	if got := f.scalar(t, `
		SELECT w.status || ' ' || (SELECT string_agg(p.role || '=' || trim_scale(p.amount)::text, ',' ORDER BY p.role)
		                             FROM project_asset_postings AS p WHERE p.withdrawal_id = w.id)
		  FROM withdrawals AS w WHERE w.id = ?`, f.payout); got != "confirmed network_fee=1.1,principal=2.5" {
		t.Fatalf("the payout settled as %s", got)
	}
}

// An EVM payout to a forwarding contract: the destination sends the ether on within the same transaction, which the
// traces show as its debit. Only spent coins that were not the treasury's make a payment by hand; this is the payout.
func TestAnEVMPayoutToAForwarderIsMatchedThoughTheDestinationSentItOn(t *testing.T) {
	f := newRecoveryFixtureOn(t, evmRecovery)
	ctx := context.Background()
	paid, destination := evmHash("forwarded"), strings.ToLower(evmRecovery.destination)
	transfer := f.landed(t, paid, destination, "2.5", 21_000_000_000_000, 0)
	var block uuid.UUID
	if err := f.db.Raw(`SELECT inclusion_block_id FROM chain_transactions WHERE id = ?`, transfer).Row().
		Scan(&block); err != nil {
		t.Fatal(err)
	}
	f.event(t, transfer, block, "recovery-block-"+paid, "evm:"+paid+":native:internal:0", "evm_native_transfer",
		map[string]string{"from:" + destination: "-2.5", "to:0x" + strings.Repeat("4f", 20): "2.5"}, "balance_delta")
	if _, err := BeginRecovery(ctx, f.db, BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"}); err != nil {
		t.Fatal(err)
	}
	if _, err := asRuntime(t, f.db, func(runtime *gorm.DB) (MatchedPayout, error) {
		return MatchRecoveredPayout(ctx, runtime, MatchRecoveredPayoutRequest{
			WithdrawalID: f.payout, TxHash: paid, Operator: "alice", Reason: "checked"})
	}); err != nil {
		t.Fatalf("match a payout its destination forwarded: %v", err)
	}
	if got := f.scalar(t, `
		SELECT w.status || ' ' || (SELECT string_agg(p.role || '=' || trim_scale(p.amount)::text, ',' ORDER BY p.role)
		                             FROM project_asset_postings AS p WHERE p.withdrawal_id = w.id)
		  FROM withdrawals AS w WHERE w.id = ?`, f.payout); got != "confirmed network_fee=0.000021,principal=2.5" {
		t.Fatalf("the forwarded EVM payout settled as %s", got)
	}
}

// A transfer that paid the payout and something more from the treasury is not the payout's alone: settling the payout
// on it would leave the books above custody, so the door refuses by name and records nothing.
func TestATransferThatMovedMoreThanThePayoutIsNotMatched(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	transfer := f.landed(t, paidHash, recoveryDestination, "2.5", 1100000, 0)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_effects (id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address,
		                           amount, raw_amount, kind)
		SELECT gen_random_uuid(), event.blockchain_id, event.id, 'from:second', 9, ?, ?, -1, '-1000000', 'balance_delta'
		  FROM chain_events AS event WHERE event.chain_transaction_id = ? AND event.event_kind = 'tron_native_transfer'`,
		f.native, recoveryTreasury, transfer)
	if _, err := BeginRecovery(ctx, f.db, BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"}); err != nil {
		t.Fatal(err)
	}
	_, err := asRuntime(t, f.db, func(runtime *gorm.DB) (MatchedPayout, error) {
		return MatchRecoveredPayout(ctx, runtime, MatchRecoveredPayoutRequest{
			WithdrawalID: f.payout, TxHash: paidHash, Operator: "alice", Reason: "checked"})
	})
	refusal := requireRecoveryRefusal(t, err, RecoveryTransferNotExact)
	for _, want := range []string{paidHash, "moved -4.6 trx", "recovery-record-outflow -pays-no-restored-payout"} {
		if !strings.Contains(refusal.Message, want) {
			t.Errorf("the refusal lacks %q: %s", want, refusal.Message)
		}
	}
	if got := f.scalar(t, `SELECT status || '/' || attempt_count || '/' ||
		(SELECT count(*) FROM recovery_outflow_decisions) || '/' ||
		(SELECT count(*) FROM withdrawal_reservations) FROM withdrawals WHERE id = ?`, f.payout); got != "queued/0/0/0" {
		t.Fatalf("the refused match left %s", got)
	}
}

func evmHash(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return "0x" + hex.EncodeToString(sum[:])
}

// An Ethereum payout the old database paid settles the same way, whatever the spelling of its hash and addresses. An
// EVM send never expires, so while a restored payout there is not yet sent the accept waits for the payout lane's
// checked treasury nonce: one whose every attempt is spent too, since the reaper fails it as unsent after the accept.
func TestAnEVMRecoveryWaitsForTheTreasuryNonceCheck(t *testing.T) {
	f := newRecoveryFixtureOn(t, evmRecovery)
	ctx := context.Background()
	paid := evmHash("paid")
	transfer := f.landed(t, paid, strings.ToLower(evmRecovery.destination), "2.5", 21_000_000_000_000, 0)
	testutil.MustExec(t, f.db, `
		INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, allowlist_revision, source, amount, raw_amount,
		                         destination_type, destination_address, fee_policy, status, requested_by,
		                         attempt_count, max_attempts)
		VALUES (?, ?, ?, 1, 'treasury', 1, '1', 'address', ?, 'normal', 'queued', 'recovery-test', 3, 3)`,
		uuid.New(), f.network, f.native, evmRecovery.destination)
	begun, err := BeginRecovery(ctx, f.db, BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"})
	if err != nil {
		t.Fatal(err)
	}
	matched, err := asRuntime(t, f.db, func(runtime *gorm.DB) (MatchedPayout, error) {
		return MatchRecoveredPayout(ctx, runtime, MatchRecoveredPayoutRequest{
			WithdrawalID: f.payout, TxHash: "0x" + strings.ToUpper(paid[2:]), Operator: "alice", Reason: "checked"})
	})
	if err != nil || matched.TransactionID != transfer {
		t.Fatalf("match = %+v, %v", matched, err)
	}
	if got := f.scalar(t, `
		SELECT w.status || ' ' || (SELECT string_agg(p.role || '=' || trim_scale(p.amount)::text, ',' ORDER BY p.role)
		                             FROM project_asset_postings AS p WHERE p.withdrawal_id = w.id)
		  FROM withdrawals AS w WHERE w.id = ?`, f.payout); got != "confirmed network_fee=0.000021,principal=2.5" {
		t.Fatalf("the matched EVM payout is %s", got)
	}
	if _, err := SetRecoveryIndexFloor(ctx, f.db, SetRecoveryIndexFloorRequest{
		BlockchainID: f.network, Index: 3, Operator: "alice", Reason: "nothing issued after the point"}); err != nil {
		t.Fatal(err)
	}
	f.scanned(t)
	accept := func() error {
		_, err := asRuntime(t, f.db, func(runtime *gorm.DB) (RecoveryHold, error) {
			hold, _, err := AcceptRecovery(ctx, runtime, AcceptRecoveryRequest{Operator: "alice", Reason: "done"})
			return hold, err
		})
		return err
	}
	if refusal := requireRecoveryRefusal(t, accept(), RecoveryNotSettled); !strings.Contains(refusal.Message,
		"the EVM payout lane has not yet checked the treasury nonce on recovery test") {
		t.Fatalf("the accept passes with no checked EVM treasury nonce: %s", refusal.Message)
	}
	// As the payout lane records it once the nonce it would sign at is checked.
	testutil.MustExec(t, f.db, `INSERT INTO recovery_nonce_readings (hold_id, blockchain_id) VALUES (?, ?)`,
		begun.Hold.ID, f.network)
	if err := accept(); err != nil {
		t.Fatalf("accept with the treasury nonce checked: %v", err)
	}
}

// Its last attempt was claimed before the point and paid after it, so the restored database sees every attempt spent and
// nothing signed. While the recovery is open nothing fails it as unsent, and the door settles it on that transfer.
func TestAPayoutWhoseLastAttemptPaidAfterThePointSettlesOnItsTransfer(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	spent := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, allowlist_revision, source, amount, raw_amount, destination_type,
			destination_address, fee_policy, status, requested_by, attempt_count, max_attempts
		) VALUES (?, ?, ?, 1, 'treasury', 4, '4', 'address', ?, 'normal', 'queued', 'recovery-test', 3, 3)`,
		spent, f.network, f.native, recoveryDestination)
	transfer := f.landed(t, paidHash, recoveryDestination, "4", 1100000, 0)
	if _, err := BeginRecovery(ctx, f.db, BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"}); err != nil {
		t.Fatal(err)
	}
	reaper, err := withdrawalreaper.NewStore(f.db)
	if err != nil {
		t.Fatal(err)
	}
	if failed, err := reaper.FailExhausted(ctx, []uuid.UUID{f.network}, 10); err != nil || failed != 0 {
		t.Fatalf("the reaper failed %d payouts during the recovery (%v): the merchant would read one the chain "+
			"shows paid as never sent", failed, err)
	}
	matched, err := asRuntime(t, f.db, func(runtime *gorm.DB) (MatchedPayout, error) {
		return MatchRecoveredPayout(ctx, runtime, MatchRecoveredPayoutRequest{
			WithdrawalID: spent, TxHash: paidHash, Operator: "alice", Reason: "its last attempt paid it"})
	})
	if err != nil || matched.TransactionID != transfer {
		t.Fatalf("match = %+v, %v", matched, err)
	}
	if got := f.scalar(t, `SELECT status || ' ' || attempt_count || '/' || max_attempts FROM withdrawals WHERE id = ?`,
		spent); got != "confirmed 4/4" {
		t.Fatalf("the spent payout is %s, want confirmed by the door's own claim", got)
	}
}

// The schema's half: no exhausted exit fails a payout while a recovery is open; fail-payout still does.
func TestTheSchemaFailsNoPayoutAsExhaustedWhileARecoveryIsOpen(t *testing.T) {
	f := newRecoveryFixture(t)
	spent := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, allowlist_revision, source, amount, raw_amount, destination_type,
			destination_address, fee_policy, status, requested_by, attempt_count, max_attempts
		) VALUES (?, ?, ?, 1, 'treasury', 4, '4', 'address', ?, 'normal', 'queued', 'recovery-test', 3, 3)`,
		spent, f.network, f.native, recoveryDestination)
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
					       failure_retryable = FALSE, last_error = ?, last_error_at = clock_timestamp(),
					       next_attempt_at = NULL, completed_at = clock_timestamp(), updated_at = clock_timestamp()
					 WHERE id = ?`, code, code, id).Error
			})
		})
		return err
	}
	accept := testutil.OpenRecoveryHold(t, f.db)
	var status strings.Builder
	if err := PrintRecoveryStatus(context.Background(), f.db, &status); err != nil {
		t.Fatal(err)
	}
	for id, marked := range map[uuid.UUID]bool{spent: true, f.payout: false} {
		var listed []string
		for _, line := range strings.Split(status.String(), "\n") {
			if strings.Contains(line, "  "+id.String()+"  ") {
				listed = append(listed, line)
			}
		}
		if len(listed) != 1 || strings.HasSuffix(listed[0], "(every attempt spent: never claimed again)") != marked {
			t.Errorf("recovery-status lists payout %s as %q, want it once, marked spent: %v", id, listed, marked)
		}
	}
	for _, code := range []string{outbound.AttemptsExhaustedCode, "withdrawal_attempts_exhausted"} {
		err := failAs(spent, code)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "55000" ||
			!strings.Contains(pgErr.Message, "keeps its last attempt while a point-in-time recovery is open") {
			t.Fatalf("failing it %s during the recovery: %v, want the hold's refusal", code, err)
		}
	}
	if err := failAs(f.payout, "failed_by_operator"); err != nil {
		t.Fatalf("fail-payout's failure during the recovery: %v", err)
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
	knownHash  = "ee55000000000000000000000000000000000000000000000000000000000005"
	sweptHash  = "ff66000000000000000000000000000000000000000000000000000000000006"
	othersHash = "ab77000000000000000000000000000000000000000000000000000000000007"
)

// Only the treasury's debits the restored database has no record of: not its own signed payout landing after the
// point, a sweep into the treasury, or a transfer between other addresses.
func TestRecoveryListsOnlyTheTreasuryDebitsTheRestoredDatabaseDidNotKnow(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	// Signed before the point, so the restored database holds its intent.
	lease, err := f.claim(t)
	if err != nil || lease.WithdrawalID != f.payout {
		t.Fatalf("claim = %+v, %v", lease, err)
	}
	testutil.MustExec(t, f.db, `
		INSERT INTO signed_transaction_intents (
			id, withdrawal_id, blockchain_id, chain_asset_id, signing_generation, withdrawal_fencing_token, protocol,
			protocol_identity, tx_hash, signed_transaction_bytes, signed_transaction_sha256, serializer,
			signer_key_reference, signer_key_version, signed_by, signed_at
		) VALUES (gen_random_uuid(), ?, ?, ?, 1, ?, 'tron', '{}', ?, '\x01'::bytea, sha256('\x01'::bytea),
		          'tron-protobuf-v1', 'recovery-test', 'v1', 'recovery-test-lane', now())`,
		f.payout, f.network, f.native, lease.FencingToken, knownHash)
	f.landed(t, knownHash, recoveryDestination, "2.5", 1100000, 0)
	const deposit = "TLsV52sRDL79HXGGm9yzwKibb6BeruhUzy"
	f.landedFrom(t, deposit, sweptHash, recoveryTreasury, "7", 1100000, 0)
	f.landedFrom(t, deposit, othersHash, recoveryDestination, "1", 1100000, 0)
	f.landed(t, paidHash, deposit, "3", 1100000, 0)
	if _, err := BeginRecovery(ctx, f.db, BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"}); err != nil {
		t.Fatal(err)
	}
	var status strings.Builder
	if err := PrintRecoveryStatus(ctx, f.db, &status); err != nil {
		t.Fatal(err)
	}
	listed := status.String()[strings.Index(status.String(), "did not know:"):strings.Index(status.String(),
		"Payouts not yet sent")]
	if !strings.Contains(listed, paidHash) {
		t.Fatalf("the unknown treasury debit is not listed:\n%s", listed)
	}
	for _, hash := range []string{knownHash, sweptHash, othersHash} {
		if strings.Contains(listed, hash) {
			t.Errorf("%s is listed as a transfer the restored database did not know:\n%s", hash, listed)
		}
	}
	_, _, err = AcceptRecovery(ctx, f.db, AcceptRecoveryRequest{Operator: "alice", Reason: "too early"})
	if refusal := requireRecoveryRefusal(t, err, RecoveryNotSettled); !strings.Contains(
		refusal.Message, "1 treasury transfer(s)") {
		t.Fatalf("the accept refusal counts another number of unknown transfers: %s", refusal.Message)
	}
}
