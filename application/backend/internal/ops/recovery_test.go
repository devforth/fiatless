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

	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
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
		          FROM ledger_postings AS p WHERE p.withdrawal_id = w.id) || ' ' ||
		       (SELECT string_agg(r.purpose || '=' || r.status, ',' ORDER BY r.purpose)
		          FROM withdrawal_reservations AS r WHERE r.withdrawal_id = w.id) || ' ' ||
		       (SELECT string_agg(e.event_type, ',' ORDER BY e.occurred_at)
		          FROM outbox_events AS e WHERE e.aggregate_id = w.id::text)
		  FROM withdrawals AS w WHERE w.id = ?`, transfer, f.payout); got !=
		"confirmed "+paidHash+" true network_fee=1.1,principal=2.5 network_fee=consumed,principal=consumed "+
			"payout.queued,payout.broadcast,payout.confirming,payout.confirmed" {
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
	index, err := repositories.NewRepositories(f.db).WalletMeta.IncrementLastIndex(ctx, f.network, f.family.treasury)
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

// Run twice by mistake too: its output names the recovery it closed and what to enter again.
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
	if _, err := SetRecoveryIndexFloor(ctx, f.db, SetRecoveryIndexFloorRequest{BlockchainID: f.network, Index: 9,
		Operator: "bob", Reason: "the log"}); err != nil {
		t.Fatal(err)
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
		for _, said := range []string{"Closed recovery " + before.ID.String(), "recovery-index-floor on every network",
			"reaching back to " + stamp(want)} {
			if !strings.Contains(output, said) {
				t.Fatalf("begin run again does not say %q:\n%s", said, output)
			}
		}
		var status strings.Builder
		if err := PrintRecoveryStatus(ctx, f.db, &status); err != nil {
			t.Fatal(err)
		}
		for _, said := range []string{"it found recovery " + before.ID.String(), "no deposit index floor is set"} {
			if !strings.Contains(status.String(), said) {
				t.Fatalf("recovery-status does not say %q:\n%s", said, status.String())
			}
		}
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

// Before: a backup taken during an open recovery, scanned and floored, brought it back as finished: the accept passed
// before the scanner had read one block since the restore, and the lane took the payout the lost database had paid.
func TestABackupTakenDuringARecoveryWaitsForEveryScannerAgain(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	begin := func(db *gorm.DB) BegunRecovery {
		t.Helper()
		begun, err := asRuntime(t, db, func(runtime *gorm.DB) (BegunRecovery, error) {
			return BeginRecovery(ctx, runtime, BeginRecoveryRequest{
				RecoveryPoint: time.Now(), Operator: "bob", Reason: "restored"})
		})
		if err != nil {
			t.Fatal(err)
		}
		return begun
	}
	accept := func(db *gorm.DB) error {
		_, err := asRuntime(t, db, func(runtime *gorm.DB) (RecoveryHold, error) {
			hold, _, err := AcceptRecovery(ctx, runtime, AcceptRecoveryRequest{Operator: "alice", Reason: "checked"})
			return hold, err
		})
		return err
	}
	first := begin(f.db)
	if _, err := SetRecoveryIndexFloor(ctx, f.db, SetRecoveryIndexFloorRequest{BlockchainID: f.network, Index: 3,
		Operator: "alice", Reason: "the log"}); err != nil {
		t.Fatal(err)
	}
	f.scanned(t)
	restore := testutil.Dump(t, f.db)
	if err := accept(f.db); err != nil {
		t.Fatalf("accept the first recovery: %v", err)
	}
	if lease, err := f.claim(t); err != nil || lease.WithdrawalID != f.payout {
		t.Fatalf("the lost database's lane took %+v, %v; want the payout", lease, err)
	}

	restored := *f
	restored.db = restore(t)
	lane, err := outbound.NewStore(restored.db, outbound.Lane{Name: "tron", Namespace: "tron", Protocol: "tron"})
	if err != nil {
		t.Fatal(err)
	}
	restored.lane = lane
	if second := begin(restored.db); second.Superseded == nil || second.Superseded.ID != first.Hold.ID {
		t.Fatalf("recovery-begin on the backup closed %+v, want the backup's own %s", second.Superseded, first.Hold.ID)
	}
	refusal := requireRecoveryRefusal(t, accept(restored.db), RecoveryNotSettled)
	for _, want := range []string{"has not yet read the blocks of the first 5 minutes", "no deposit index floor"} {
		if !strings.Contains(refusal.Message, want) {
			t.Errorf("the accept refusal lacks %q: %s", want, refusal.Message)
		}
	}
	if lease, err := restored.claim(t); !errors.Is(err, outbound.ErrNoWork) {
		t.Fatalf("the restored lane took %s, which the lost database had paid (%v)", lease.WithdrawalID, err)
	}
}

// Before: a standby promoted while the api ran, or a restore nobody declared, brought back a recovery with every step
// done: the accept closed it and recorded the new cluster, so nothing ever held what the lost database had paid. Fail
// payout trusted the same steps, and the lost primary's send could pay the payout after it.
func TestARecoveryOpenedOnAnotherClusterIsNotAccepted(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	const elsewhere = "this recovery was opened on another cluster: run recovery-begin"
	begin := func() {
		t.Helper()
		if _, err := BeginRecovery(ctx, f.db, BeginRecoveryRequest{RecoveryPoint: time.Now(), Operator: "bob",
			Reason: "restored"}); err != nil {
			t.Fatal(err)
		}
		if _, err := SetRecoveryIndexFloor(ctx, f.db, SetRecoveryIndexFloorRequest{BlockchainID: f.network, Index: 3,
			Operator: "bob", Reason: "the log"}); err != nil {
			t.Fatal(err)
		}
		f.scanned(t)
	}
	accept := func() error {
		_, err := asRuntime(t, f.db, func(runtime *gorm.DB) (RecoveryHold, error) {
			hold, _, err := AcceptRecovery(ctx, runtime, AcceptRecoveryRequest{Operator: "alice", Reason: "checked"})
			return hold, err
		})
		return err
	}
	status := func() string {
		t.Helper()
		var status strings.Builder
		if err := PrintRecoveryStatus(ctx, f.db, &status); err != nil {
			t.Fatal(err)
		}
		return status.String()
	}
	overdue := f.overduePayout(t)
	begin()
	f.restore(t)
	_, err := failPayoutAsRuntime(t, f.db, failRequest(t, f.db, overdue))
	refusedFailPayout(t, err, FailPayoutRecoveryUnsettled, "restart the api or run recovery-begin")
	if refusal := requireRecoveryRefusal(t, accept(), RecoveryNotSettled); !strings.HasSuffix(refusal.Message,
		"stays open:\n  - "+elsewhere) {
		t.Fatalf("on another cluster the accept says %q, want that alone", refusal.Message)
	}
	if said := status(); !strings.Contains(said, "Before recovery-accept:\n  - "+elsewhere) {
		t.Fatalf("recovery-status does not name the other cluster:\n%s", said)
	}
	if lease, err := f.claim(t); !errors.Is(err, outbound.ErrNoWork) {
		t.Fatalf("the lane took %s, which the lost database had paid (%v)", lease.WithdrawalID, err)
	}
	begin()
	if said := status(); !strings.Contains(said, "nothing holds it: recovery-accept") {
		t.Fatalf("with its own recovery begun and settled, recovery-status says:\n%s", said)
	}
	// An identity nobody can read proves no other cluster.
	f.restore(t)
	testutil.MustExec(t, f.db, `
		CREATE OR REPLACE FUNCTION public.database_identity_now(OUT system_identifier text, OUT timeline bigint)
		    LANGUAGE sql AS $$ SELECT NULL::text, NULL::bigint $$`)
	if err := accept(); err != nil {
		t.Fatalf("accept on an unreadable identity: %v", err)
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

	xrpl := xrplNetwork(t, f.db)
	foreign := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, amount,
		                         destination_type, destination_address, fee_policy, status, requested_by, external_id)
		VALUES (?, ?, ?, 1, 'address', 'rf1BiGeXwwQoi8Z2ueFYTEXSwuJYfV2Jpn', 'normal',
		        'queued', 'recovery-test', gen_random_uuid()::text)`, foreign, xrpl, nativeAssetID(t, f.db, xrpl))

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
		failure_message = 'test', next_attempt_at = NULL, completed_at = now()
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
	if !strings.Contains(refusal.Message, "treasury transfer(s)") {
		t.Errorf("the accept refusal does not name the undecided transfers: %s", refusal.Message)
	}
	if strings.Contains(refusal.Message, "has not yet read the blocks") || strings.Contains(refusal.Message, "floor") {
		t.Errorf("the accept refusal names what is done: %s", refusal.Message)
	}
}

// With no wallets row holding the treasury no incident can be raised, so recovery-record-outflow refuses by name
// and records nothing, its decision and audit row included: the transfer stays undecided and keeps the recovery open.
func TestRecordingAnOutflowNoTreasuryWalletRowNamesIsRefused(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	if _, err := BeginRecovery(ctx, f.db, BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"}); err != nil {
		t.Fatal(err)
	}
	testutil.MustExec(t, f.db, `DELETE FROM wallets WHERE derivation_index = 0
		AND meta_id IN (SELECT id FROM wallet_meta WHERE blockchain_id = ?)`, f.network)
	sent := f.landed(t, otherHash, "TLsV52sRDL79HXGGm9yzwKibb6BeruhUzy", "2.5", 1100000, 0)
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
		                             FROM ledger_postings AS p WHERE p.withdrawal_id = w.id) || ' ' ||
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
		INSERT INTO ledger_postings (
			id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount, role,
			source_type, chain_effect_id, created_by, effective_at, created_at)
		SELECT gen_random_uuid(), account.id, effect.blockchain_id, effect.chain_asset_id, 'debit', 2.5,
		       'chain_effect', 'chain_effect', effect.id, 'recovery-test', now(), now()
		  FROM chain_effects AS effect
		  JOIN chain_events AS event ON event.id = effect.event_id
		  JOIN ledger_accounts AS account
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
		INSERT INTO ledger_postings (
			id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount, role,
			source_type, chain_effect_id, created_by, effective_at, created_at)
		SELECT gen_random_uuid(), account.id, effect.blockchain_id, effect.chain_asset_id, 'credit', 2.5,
		       'chain_effect', 'chain_effect', effect.id, 'recovery-test', now(), now()
		  FROM chain_effects AS effect
		  JOIN chain_events AS event ON event.id = effect.event_id
		  JOIN ledger_accounts AS account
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
		                             FROM ledger_postings AS p WHERE p.withdrawal_id = w.id)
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
		                             FROM ledger_postings AS p WHERE p.withdrawal_id = w.id)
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
// A send another node's mempool still holds passed that clean reading, and a new send at the next nonce could
// land beside it. The accept takes the highest nonce each EVM treasury used on the old instance and waits until the
// nonces are known taken past it; a network with no EVM treasury needs no statement.
func TestAnEVMRecoveryWaitsForTheTreasuryNonceCheck(t *testing.T) {
	f := newRecoveryFixtureOn(t, evmRecovery)
	ctx := context.Background()
	paid := evmHash("paid")
	transfer := f.landed(t, paid, strings.ToLower(evmRecovery.destination), "2.5", 21_000_000_000_000, 0)
	testutil.MustExec(t, f.db, `
		INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, amount,
		                         destination_type, destination_address, fee_policy, status, requested_by,
		                         attempt_count, max_attempts, external_id)
		VALUES (?, ?, ?, 1, 'address', ?, 'normal', 'queued', 'recovery-test', 3, 3, gen_random_uuid()::text)`,
		uuid.New(), f.network, f.native, evmRecovery.destination)
	// An EVM network without a treasury.
	seedEVMRecoveryNetwork(t, f.db, "no treasury", "17000")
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
		                             FROM ledger_postings AS p WHERE p.withdrawal_id = w.id)
		  FROM withdrawals AS w WHERE w.id = ?`, f.payout); got != "confirmed network_fee=0.000021,principal=2.5" {
		t.Fatalf("the matched EVM payout is %s", got)
	}
	if _, err := SetRecoveryIndexFloor(ctx, f.db, SetRecoveryIndexFloorRequest{
		BlockchainID: f.network, Index: 3, Operator: "alice", Reason: "nothing issued after the point"}); err != nil {
		t.Fatal(err)
	}
	f.scanned(t)
	five := uint64(5)
	accept := func(stated map[uuid.UUID]*uint64) error {
		_, err := asRuntime(t, f.db, func(runtime *gorm.DB) (RecoveryHold, error) {
			hold, _, err := AcceptRecovery(ctx, runtime, AcceptRecoveryRequest{
				Operator: "alice", Reason: "done", OldEVMNonces: stated})
			return hold, err
		})
		return err
	}
	if refusal := requireRecoveryRefusal(t, accept(map[uuid.UUID]*uint64{f.network: &five}), RecoveryNotSettled); !strings.Contains(
		refusal.Message, "the EVM payout lane has not yet checked the treasury nonce on recovery test") {
		t.Fatalf("the accept passes with no checked EVM treasury nonce: %s", refusal.Message)
	}
	// As the payout lane records it once the nonce it would sign at is checked.
	testutil.MustExec(t, f.db, `INSERT INTO recovery_send_readings (hold_id, blockchain_id) VALUES (?, ?)`,
		begun.Hold.ID, f.network)
	unstated := "no -old-evm-nonce " + f.network.String() + "=<n> states the highest nonce the recovery test treasury"
	if refusal := requireRecoveryRefusal(t, accept(nil), RecoveryOldSendsUnstated); !strings.Contains(
		refusal.Message, unstated) || strings.Contains(refusal.Message, "no treasury") {
		t.Fatalf("the accept without a statement: %s", refusal.Message)
	}
	stranger := uuid.New()
	if refusal := requireRecoveryRefusal(t, accept(map[uuid.UUID]*uint64{f.network: &five, stranger: nil}),
		RecoveryOldSendsUnstated); !strings.Contains(refusal.Message, "-old-evm-nonce names "+stranger.String()+
		", which holds no EVM treasury") {
		t.Fatalf("a statement for a network with no EVM treasury: %s", refusal.Message)
	}
	// Nonce 5 used elsewhere: refused while the nonces are known taken below 5, and below 5 still at an answer of 5.
	for _, answered := range []int64{0, 5} {
		if answered > 0 {
			f.nonceAnswered(t, answered)
			f.scanned(t)
		}
		if refusal := requireRecoveryRefusal(t, accept(map[uuid.UUID]*uint64{f.network: &five}),
			RecoveryOldSendsUnstated); !strings.Contains(refusal.Message, fmt.Sprintf(
			"the recovery test treasury's nonces below %d alone are this database's own or proven taken, so "+
				"nonce 5", answered)) {
			t.Fatalf("the accept with the nonces taken below %d: %s", answered, refusal.Message)
		}
	}
	f.nonceAnswered(t, 6)
	f.scanned(t)
	if out, err := cliAs(t, f.db, "recovery-accept", "-old-evm-nonce", f.network.String()+"=5", "-operator", "alice",
		"-reason", "done"); err != nil {
		t.Fatalf("accept with nonce 5 taken: %v\n%s", err, out)
	}
	if got := f.scalar(t, `SELECT metadata -> 'old_evm_nonces' ->> ? FROM audit_events WHERE action = 'recovery.accepted'`,
		f.network.String()); got != "5" {
		t.Fatalf("the accept's audit row records the statement %q, want 5", got)
	}
}

// Every nonce below the restored database's cursor is one it signed or adopted, so it tracks the send there: a statement
// below the cursor needs no answer from the chain.
func TestTheRestoredCursorCountsTheNoncesBelowItTaken(t *testing.T) {
	f := newRecoveryFixtureOn(t, evmRecovery)
	ctx := context.Background()
	begun, err := BeginRecovery(ctx, f.db, BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := SetRecoveryIndexFloor(ctx, f.db, SetRecoveryIndexFloorRequest{
		BlockchainID: f.network, Index: 3, Operator: "alice", Reason: "nothing issued after the point"}); err != nil {
		t.Fatal(err)
	}
	f.scanned(t)
	testutil.MustExec(t, f.db, `INSERT INTO recovery_send_readings (hold_id, blockchain_id) VALUES (?, ?)`,
		begun.Hold.ID, f.network)
	// The restored database signed through nonce 5 (the guard of the fixture's chain code steps aside).
	testutil.WithTriggersDisabled(t, f.db, "evm_account_nonce_states", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO evm_account_nonce_states (id, blockchain_id, address, next_nonce)
			VALUES (gen_random_uuid(), ?, ?, 6)`, f.network, strings.ToLower(evmRecovery.treasury))
	})
	accept := func(nonce uint64) error {
		_, err := asRuntime(t, f.db, func(runtime *gorm.DB) (RecoveryHold, error) {
			hold, _, err := AcceptRecovery(ctx, runtime, AcceptRecoveryRequest{
				Operator: "alice", Reason: "done", OldEVMNonces: map[uuid.UUID]*uint64{f.network: &nonce}})
			return hold, err
		})
		return err
	}
	if refusal := requireRecoveryRefusal(t, accept(6), RecoveryOldSendsUnstated); !strings.Contains(refusal.Message,
		"nonces below 6 alone are this database's own or proven taken, so nonce 6") {
		t.Fatalf("the accept with nonce 6 stated: %s", refusal.Message)
	}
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

// Its last attempt was claimed before the point and paid after it, so the restored database sees every attempt spent and
// nothing signed. While the recovery is open nothing fails it as unsent, and the door settles it on that transfer.
func TestAPayoutWhoseLastAttemptPaidAfterThePointSettlesOnItsTransfer(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	spent := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, amount, destination_type,
			destination_address, fee_policy, status, requested_by, attempt_count, max_attempts, external_id
		) VALUES (?, ?, ?, 4, 'address', ?, 'normal', 'queued', 'recovery-test', 3, 3, gen_random_uuid()::text)`,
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

// The schema's half: no exhausted exit fails a payout while a recovery is open; Fail payout still does.
func TestTheSchemaFailsNoPayoutAsExhaustedWhileARecoveryIsOpen(t *testing.T) {
	f := newRecoveryFixture(t)
	spent := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, amount, destination_type,
			destination_address, fee_policy, status, requested_by, attempt_count, max_attempts, external_id
		) VALUES (?, ?, ?, 4, 'address', ?, 'normal', 'queued', 'recovery-test', 3, 3, gen_random_uuid()::text)`,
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
					       last_error = ?, last_error_at = clock_timestamp(),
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
		for line := range strings.SplitSeq(status.String(), "\n") {
			if strings.Contains(line, "  "+id.String()+"  ") {
				listed = append(listed, line)
			}
		}
		if len(listed) != 1 || strings.HasSuffix(listed[0], "(every attempt spent: never claimed again)") != marked {
			t.Errorf("recovery-status lists payout %s as %q, want it once, marked spent: %v", id, listed, marked)
		}
	}
	var pgErr *pgconn.PgError
	if err := failAs(spent, outbound.AttemptsExhaustedCode); !errors.As(err, &pgErr) || pgErr.Code != "55000" ||
		!strings.Contains(pgErr.Message, "keeps its last attempt while a point-in-time recovery is open") {
		t.Fatalf("failing it as attempts_exhausted during the recovery: %v, want the hold's refusal", err)
	}
	if err := failAs(f.payout, "failed_by_operator"); err != nil {
		t.Fatalf("Fail payout's failure during the recovery: %v", err)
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

// Attacker-chosen dust: a million transfers read since the point, each paying one of ours from a stranger. Every door
// of the recovery reads them all inside a minute and a half on statistics from before the dust, on none and on fresh
// ones; then recovery-record-outflow decides the one treasury transfer among them and recovery-accept closes it.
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
	payout := seedQueuedPayout(t, f.db, f.network, f.native, 2*time.Hour)
	if _, err := BeginRecovery(ctx, f.db, BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"}); err != nil {
		t.Fatal(err)
	}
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
	// Among them, one treasury transfer the restored database did not know.
	f.landed(t, otherHash, "TLsV52sRDL79HXGGm9yzwKibb6BeruhUzy", "7", 1100000, 0)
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
	check := func(want string) {
		t.Helper()
		var refusal *DoorRefusal
		err := timed("Fail payout's recovery check", func(cut context.Context) error {
			return f.db.WithContext(cut).Transaction(func(tx *gorm.DB) error {
				var err error
				refusal, err = failPayoutDuringRecovery(tx, payout, f.network)
				return err
			})
		})
		if err != nil || (refusal == nil) != (want == "") || refusal != nil && refusal.Code != want {
			t.Errorf("Fail payout's recovery check: %+v, %v, want %q", refusal, err, want)
		}
	}
	accept := func() error {
		return timed("recovery-accept", func(cut context.Context) error {
			_, _, err := AcceptRecovery(cut, f.db, AcceptRecoveryRequest{Operator: "alice", Reason: "decided"})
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
		check(FailPayoutRecoveryUnsettled)
		var status strings.Builder
		if err := timed("recovery-status", func(cut context.Context) error {
			return PrintRecoveryStatus(cut, f.db, &status)
		}); err != nil || !strings.Contains(status.String(), otherHash) {
			t.Errorf("recovery-status: %v\n%s", err, status.String())
		}
		if err := accept(); !strings.Contains(fmt.Sprint(err), "1 treasury transfer(s)") {
			t.Errorf("the accept: %v, want a refusal naming the one undecided transfer", err)
		}
		if t.Failed() {
			// Each further state would wait out every cut door again.
			t.FailNow()
		}
	}
	// The way out, on no statistics: the transfer decided, the floor set, the recovery accepted.
	testutil.MustExec(t, f.db, absent)
	if err := timed("recovery-record-outflow", func(cut context.Context) error {
		_, err := RecordRecoveredOutflow(cut, f.db, RecordRecoveredOutflowRequest{BlockchainID: f.network,
			TxHash: otherHash, Operator: "alice", Reason: "a send by hand"})
		return err
	}); err != nil {
		t.Fatalf("record: %v", err)
	}
	check("")
	if _, err := SetRecoveryIndexFloor(ctx, f.db, SetRecoveryIndexFloorRequest{
		BlockchainID: f.network, Index: 3, Operator: "alice", Reason: "nothing issued after the point"}); err != nil {
		t.Fatal(err)
	}
	if err := accept(); err != nil {
		t.Fatalf("the accept with every transfer decided: %v", err)
	}
}

// Before: during a recovery Fail payout failed a restored payout the old database had paid after the point; the match
// door then refused it, recovery-record-outflow recorded the paying transfer with no warning, and the merchant had the
// amount back. Now Fail payout waits until the recovery shows the payout unpaid and names the match when it was paid,
// and a transfer that surfaces after such a failure is recorded only on the operator's word.
func TestFailPayoutWaitsUntilTheRecoveryShowsTheOldDatabaseDidNotPayIt(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	overdue := func(amount string) uuid.UUID {
		id := uuid.New()
		testutil.MustExec(t, f.db, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, amount, destination_type,
				destination_address, fee_policy, status, requested_by, created_at, external_id
			) VALUES (?, ?, ?, ?::numeric, 'address', ?, 'normal', 'queued', 'recovery-test',
			          now() - interval '2 hours', gen_random_uuid()::text)`, id, f.network, f.native, amount, recoveryDestination)
		return id
	}
	paid, unpaid, earlier, between := overdue("1.5"), overdue("4"), overdue("5"), overdue("6")
	fail := func(id uuid.UUID) error {
		_, err := failPayoutAsRuntime(t, f.db, failRequest(t, f.db, id))
		return err
	}
	record := func(txHash string, attested bool) error {
		_, err := asRuntime(t, f.db, func(runtime *gorm.DB) (RecordedOutflow, error) {
			return RecordRecoveredOutflow(ctx, runtime, RecordRecoveredOutflowRequest{BlockchainID: f.network,
				TxHash: txHash, PaysNoRestoredPayout: attested, Operator: "alice", Reason: "a send by hand"})
		})
		return err
	}
	// Failed by the old database before the point.
	if err := fail(earlier); err != nil {
		t.Fatal(err)
	}

	f.restore(t)
	refusedFailPayout(t, fail(unpaid), FailPayoutRecoveryUnsettled, "restart the api or run recovery-begin")
	// Failed on the changed database before the recovery opened, by a door that does not ask.
	testutil.MustExec(t, f.db, `
		UPDATE withdrawals SET status = 'failed', failure_code = 'failed_by_operator', failure_message = 'a test',
		       next_attempt_at = NULL, completed_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE id = ?`, between)
	if _, err := asRuntime(t, f.db, func(runtime *gorm.DB) (*RecoveryHold, error) {
		return GuardDatabaseIdentity(ctx, runtime)
	}); err != nil {
		t.Fatal(err)
	}
	premise := func() {
		t.Helper()
		if got := f.scalar(t, `
			SELECT (earlier.completed_at < hold.restored_through AND hold.restored_through <= later.completed_at
			        AND later.completed_at < hold.opened_at)::text
			  FROM recovery_holds AS hold, withdrawals AS earlier, withdrawals AS later
			 WHERE earlier.id = ? AND later.id = ?`, earlier, between); got != "true" {
			t.Fatalf("premise: one payout failed before the recovery's reach, one inside it before it opened: %s", got)
		}
	}
	premise()
	refusedFailPayout(t, fail(unpaid), FailPayoutRecoveryUnsettled,
		"the scanner of reconciliation resolution test (live:tron:canonical:v1) has not yet read")
	// What the old database sent after the point: a send by hand first, then the payment of a restored payout.
	f.landed(t, otherHash, "TLsV52sRDL79HXGGm9yzwKibb6BeruhUzy", "7", 1100000, 0)
	f.landed(t, paidHash, recoveryDestination, "1.5", 1100000, 0)
	f.landed(t, earlierHash, recoveryDestination, "5", 1100000, 0)
	f.landed(t, betweenHash, recoveryDestination, "6", 1100000, 0)
	matchIt := "recovery-match-payout -withdrawal " + paid.String() + " -tx " + paidHash
	refusedFailPayout(t, fail(paid), FailPayoutPaidAfterThePoint, matchIt)
	// Opened past its first minutes by the database clock, what failed around it moving with it.
	testutil.MustExec(t, f.db, `UPDATE recovery_holds SET opened_at = opened_at - interval '`+recoveryReadMargin+
		` 1 second', restored_through = restored_through - interval '`+recoveryReadMargin+` 1 second'`)
	testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE withdrawals SET completed_at = completed_at - interval '`+recoveryReadMargin+
			` 1 second' WHERE id IN (?, ?)`, earlier, between)
	})
	premise()
	f.scanned(t)
	refusedFailPayout(t, fail(paid), FailPayoutPaidAfterThePoint, matchIt)
	refusedFailPayout(t, fail(unpaid), FailPayoutRecoveryUnsettled, otherHash, "decide it as recovery-status lists it")
	for _, id := range []uuid.UUID{paid, unpaid} {
		if got := payoutAfterDoor(t, f.db, id); got != "queued/-/false events=0 audits=0 case=none" {
			t.Fatalf("a refused Fail payout left payout %s %s", id, got)
		}
	}

	// Step 1, then step 2: the transfers decided, the payout no transfer paid fails.
	if _, err := asRuntime(t, f.db, func(runtime *gorm.DB) (MatchedPayout, error) {
		return MatchRecoveredPayout(ctx, runtime, MatchRecoveredPayoutRequest{
			WithdrawalID: paid, TxHash: paidHash, Operator: "alice", Reason: "the old database sent it"})
	}); err != nil {
		t.Fatalf("match: %v", err)
	}
	if err := record(otherHash, false); err != nil {
		t.Fatalf("record the send by hand: %v", err)
	}
	// It pays exactly a payout failed before the point the recovery reaches back to: nothing to vouch for.
	if err := record(earlierHash, false); err != nil {
		t.Fatalf("record a transfer paying a payout failed before the recovery: %v", err)
	}
	// One failed inside that reach is named, though it failed before the recovery opened.
	if refusal := requireRecoveryRefusal(t, record(betweenHash, false), RecoveryTransferPaysPayout); !strings.Contains(
		refusal.Message, "payout "+between.String()+" (failed_by_operator at ") {
		t.Fatalf("the refusal does not name the payout failed inside the recovery's reach: %s", refusal.Message)
	}
	if err := record(betweenHash, true); err != nil {
		t.Fatalf("record on the operator's word: %v", err)
	}
	if err := fail(unpaid); err != nil {
		t.Fatalf("Fail payout once every transfer is decided: %v", err)
	}
	if got := payoutAfterDoor(t, f.db, unpaid); got != "failed/failed_by_operator/true events=1 audits=1 case=none" {
		t.Fatalf("the unpaid payout is %s", got)
	}

	// A transfer the scanner reads only now pays the payout failed during the recovery.
	f.landed(t, lateHash, recoveryDestination, "4", 1100000, 0)
	var status strings.Builder
	if err := PrintRecoveryStatus(ctx, f.db, &status); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"pays payout " + unpaid.String() + " exactly, which failed (failed_by_operator at ",
		"recovery-record-outflow -network " + f.network.String() + " -tx " + lateHash + " -pays-no-restored-payout"} {
		if !strings.Contains(status.String(), want) {
			t.Errorf("recovery-status lacks %q:\n%s", want, status.String())
		}
	}
	if strings.Contains(status.String(), "recovery-match-payout -withdrawal "+unpaid.String()) {
		t.Errorf("recovery-status offers a match the door refuses:\n%s", status.String())
	}
	err := record(lateHash, false)
	if refusal := requireRecoveryRefusal(t, err, RecoveryTransferPaysPayout); !strings.Contains(refusal.Message,
		"payout "+unpaid.String()+" (failed_by_operator at ") ||
		!strings.Contains(refusal.Message, "which failed after the point this recovery reaches back to") {
		t.Fatalf("the refusal does not name the failed payout: %s", refusal.Message)
	}
	if err := record(lateHash, true); err != nil {
		t.Fatalf("record on the operator's word: %v", err)
	}
}

func refusedFailPayout(t *testing.T, err error, code string, wants ...string) {
	t.Helper()
	var refusal *DoorRefusal
	if !errors.As(err, &refusal) || refusal.Code != code {
		t.Fatalf("Fail payout = %v, want the %s refusal", err, code)
	}
	for _, want := range wants {
		if !strings.Contains(refusal.Message, want) {
			t.Fatalf("the %s refusal lacks %q: %s", code, want, refusal.Message)
		}
	}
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

// An EVM or Bitcoin send never expires, and one the old database left in a mempool is listed only once it lands: as
// the accept does, Fail payout waits for the payout lane's reading that none is pending.
func TestFailPayoutWaitsForThePayoutLanesReadingWhereSendsNeverExpire(t *testing.T) {
	f := newRecoveryFixtureOn(t, evmRecovery)
	payout := f.overduePayout(t)
	begun, err := BeginRecovery(context.Background(), f.db, BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"})
	if err != nil {
		t.Fatal(err)
	}
	f.scanned(t)
	_, err = failPayoutAsRuntime(t, f.db, failRequest(t, f.db, payout))
	refusedFailPayout(t, err, FailPayoutRecoveryUnsettled, "may still wait in a mempool",
		"the EVM payout lane has not yet checked the treasury nonce on recovery test")
	testutil.MustExec(t, f.db, `INSERT INTO recovery_send_readings (hold_id, blockchain_id) VALUES (?, ?)`,
		begun.Hold.ID, f.network)
	if _, err := failPayoutAsRuntime(t, f.db, failRequest(t, f.db, payout)); err != nil {
		t.Fatalf("Fail payout once the payout lane read no send pending: %v", err)
	}
}

func (f *recoveryFixture) blockers(t *testing.T, hold RecoveryHold) string {
	t.Helper()
	var blockers []string
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		var err error
		blockers, err = recoveryBlockers(tx, hold)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return strings.Join(blockers, "\n")
}

// A clean reading, then a tick that sees a treasury transaction pending, as a load-balanced provider answers: the accept
// waits on that drift, so Fail payout waits too, or the old database's send could pay a payout failed meanwhile.
func TestFailPayoutWaitsForATreasuryTransactionSeenPendingAfterTheLanesReading(t *testing.T) {
	f := newRecoveryFixtureOn(t, evmRecovery)
	payout := f.overduePayout(t)
	begun, err := BeginRecovery(context.Background(), f.db, BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"})
	if err != nil {
		t.Fatal(err)
	}
	f.scanned(t)
	testutil.MustExec(t, f.db, `INSERT INTO recovery_send_readings (hold_id, blockchain_id) VALUES (?, ?)`,
		begun.Hold.ID, f.network)
	testutil.MustExec(t, f.db, `
		INSERT INTO evm_treasury_nonce_drifts (blockchain_id, address, pending_nonce, next_nonce)
		VALUES (?, ?, 8, 7)`, f.network, strings.ToLower(f.family.treasury))
	if blockers := f.blockers(t, begun.Hold); !strings.Contains(blockers, "recovery test: pending 8, next 7") {
		t.Fatalf("the accept does not wait on the drift: %s", blockers)
	}
	_, err = failPayoutAsRuntime(t, f.db, failRequest(t, f.db, payout))
	refusedFailPayout(t, err, FailPayoutRecoveryUnsettled, "pending 8, next 7; TreasuryNonceDrift")
	if got := payoutAfterDoor(t, f.db, payout); got != "queued/-/false events=0 audits=0 case=none" {
		t.Fatalf("a refused Fail payout left the payout %s", got)
	}
	// The lane's next clean tick deletes the drift and keeps its reading.
	testutil.MustExec(t, f.db, `DELETE FROM evm_treasury_nonce_drifts WHERE blockchain_id = ?`, f.network)
	if _, err := failPayoutAsRuntime(t, f.db, failRequest(t, f.db, payout)); err != nil {
		t.Fatalf("Fail payout once the payout lane reads no send pending: %v", err)
	}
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
// the lane records a drift, with the answer at the confirmed block that shows that nonce taken. Matched, the landed
// send explains the drift: it does not hold the accept until it sinks.
func TestADriftLeftOnceTheLastPayoutIsMatchedDoesNotHoldTheAccept(t *testing.T) {
	f := newRecoveryFixtureOn(t, evmRecovery)
	ctx := context.Background()
	paid := evmHash("paid")
	begun, err := BeginRecovery(ctx, f.db, BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"})
	if err != nil {
		t.Fatal(err)
	}
	f.landed(t, paid, strings.ToLower(evmRecovery.destination), "2.5", 21_000_000_000_000, 0)
	f.drifted(t, 8, 7)
	f.nonceAnswered(t, 8)
	if _, err := SetRecoveryIndexFloor(ctx, f.db, SetRecoveryIndexFloorRequest{
		BlockchainID: f.network, Index: 3, Operator: "alice", Reason: "nothing issued after the point"}); err != nil {
		t.Fatal(err)
	}
	f.scanned(t)
	if blockers := f.blockers(t, begun.Hold); strings.Contains(blockers, "pending 8, next 7") ||
		!strings.Contains(blockers, "1 treasury transfer(s) on recovery test") {
		t.Fatalf("the landed send is not what the accept waits on: %s", blockers)
	}
	if _, err := asRuntime(t, f.db, func(runtime *gorm.DB) (MatchedPayout, error) {
		return MatchRecoveredPayout(ctx, runtime, MatchRecoveredPayoutRequest{
			WithdrawalID: f.payout, TxHash: paid, Operator: "alice", Reason: "the old database sent it"})
	}); err != nil {
		t.Fatalf("match: %v", err)
	}
	// T took nonce 7, the old database's highest.
	seven := uint64(7)
	if _, err := asRuntime(t, f.db, func(runtime *gorm.DB) (RecoveryHold, error) {
		hold, _, err := AcceptRecovery(ctx, runtime, AcceptRecoveryRequest{Operator: "alice", Reason: "matched",
			OldEVMNonces: map[uuid.UUID]*uint64{f.network: &seven}})
		return hold, err
	}); err != nil {
		t.Fatalf("the accept with the last payout matched: %v", err)
	}
}

// Before: the old database's send T paid the restored payout and its send X, of a payout requested after the point, was
// still pending (pending 9, next 7). Once T was matched no payout waited, so the drift held nothing: the accept passed,
// X landed unlisted, and the merchant's request again was paid twice once X's nonce sank. Now a drift no landed send
// explains holds the accept and Fail payout until it lands, where it is decided, or the nodes drop it.
func TestADriftNoLandedSendExplainsHoldsTheAcceptThoughThePayoutIsMatched(t *testing.T) {
	for _, outcome := range []string{"it lands", "the nodes drop it"} {
		t.Run(outcome, func(t *testing.T) {
			f := newRecoveryFixtureOn(t, evmRecovery)
			ctx := context.Background()
			paid, later := evmHash("r29m-paid"), evmHash("r29m-requested-after-the-point")
			begun, err := BeginRecovery(ctx, f.db, BeginRecoveryRequest{
				RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"})
			if err != nil {
				t.Fatal(err)
			}
			// T at nonce 7 landed; X at nonce 8 waits in a mempool.
			f.landed(t, paid, strings.ToLower(evmRecovery.destination), "2.5", 21_000_000_000_000, 0)
			f.drifted(t, 9, 7)
			f.nonceAnswered(t, 8)
			if _, err := SetRecoveryIndexFloor(ctx, f.db, SetRecoveryIndexFloorRequest{
				BlockchainID: f.network, Index: 3, Operator: "alice", Reason: "nothing issued after the point"}); err != nil {
				t.Fatal(err)
			}
			f.scanned(t)
			if _, err := asRuntime(t, f.db, func(runtime *gorm.DB) (MatchedPayout, error) {
				return MatchRecoveredPayout(ctx, runtime, MatchRecoveredPayoutRequest{
					WithdrawalID: f.payout, TxHash: paid, Operator: "alice", Reason: "the old database sent it"})
			}); err != nil {
				t.Fatalf("match: %v", err)
			}
			// No payout waits on the network now, as in the reviewer's run.
			pending := "still pending (recovery test: pending 9, next 7; TreasuryNonceDrift)"
			if blockers := f.blockers(t, begun.Hold); !strings.Contains(blockers, pending) {
				t.Fatalf("the accept does not wait on a send no landed one explains: %s", blockers)
			}
			var status strings.Builder
			if err := PrintRecoveryStatus(ctx, f.db, &status); err != nil || !strings.Contains(status.String(), pending) {
				t.Fatalf("recovery-status does not name the drift (%v):\n%s", err, status.String())
			}
			// X took nonce 8, the old database's highest.
			eight := uint64(8)
			accept := func() error {
				_, err := asRuntime(t, f.db, func(runtime *gorm.DB) (RecoveryHold, error) {
					hold, _, err := AcceptRecovery(ctx, runtime, AcceptRecoveryRequest{Operator: "alice", Reason: "done",
						OldEVMNonces: map[uuid.UUID]*uint64{f.network: &eight}})
					return hold, err
				})
				return err
			}
			if refusal := requireRecoveryRefusal(t, accept(), RecoveryNotSettled); !strings.Contains(
				refusal.Message, pending) {
				t.Fatalf("the accept refuses without naming the drift: %s", refusal.Message)
			}
			// X may pay any payout of the network, one restored as overdue too.
			overdue := f.overduePayout(t)
			_, err = failPayoutAsRuntime(t, f.db, failRequest(t, f.db, overdue))
			refusedFailPayout(t, err, FailPayoutRecoveryUnsettled, "pending 9, next 7; TreasuryNonceDrift")
			if outcome == "it lands" {
				f.landed(t, later, "0x00000000000000000000000000000000000beef1", "1", 21_000_000_000_000, 0)
				f.nonceAnswered(t, 9)
				f.scanned(t)
				if blockers := f.blockers(t, begun.Hold); strings.Contains(blockers, "pending 9, next 7") ||
					!strings.Contains(blockers, "1 treasury transfer(s) on recovery test") {
					t.Fatalf("landed, X is not listed for a decision in place of the drift: %s", blockers)
				}
				if _, err := asRuntime(t, f.db, func(runtime *gorm.DB) (RecordedOutflow, error) {
					return RecordRecoveredOutflow(ctx, runtime, RecordRecoveredOutflowRequest{BlockchainID: f.network,
						TxHash: later, Operator: "alice", Reason: "a payout requested after the point"})
				}); err != nil {
					t.Fatalf("record X: %v", err)
				}
			} else {
				f.drifted(t, 8, 7)
			}
			// The lane's clean reading, once the nonce it adopts has sunk.
			testutil.MustExec(t, f.db, `INSERT INTO recovery_send_readings (hold_id, blockchain_id) VALUES (?, ?)`,
				begun.Hold.ID, f.network)
			if outcome != "it lands" {
				// Dropped by the nodes this one reads, X's bytes may still wait in another's mempool.
				if refusal := requireRecoveryRefusal(t, accept(), RecoveryOldSendsUnstated); !strings.Contains(
					refusal.Message, "so nonce 8, stated used elsewhere, may still land") {
					t.Fatalf("the accept with nonce 8 not known taken: %s", refusal.Message)
				}
				// The operator spends nonce 8 by hand, as the restore runbook says.
				f.nonceAnswered(t, 9)
			}
			if err := accept(); err != nil {
				t.Fatalf("the accept once X %s: %v", map[bool]string{true: "is decided", false: "dropped"}[outcome ==
					"it lands"], err)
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

// Before: recovery-match-payout failed with the reservation guard's raw SQLSTATE 55000 while the payout's scanner was a
// moment outside its confirmation count, which read like a transfer the door cannot match. Now it refuses by name and
// writes nothing, and the same command settles the payout once the scanner is current.
func TestTheMatchDoorNamesAScannerOutsideItsCountAndSettlesOnTheRetry(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	f.landed(t, paidHash, recoveryDestination, "2.5", 1100000, 0)
	if _, err := BeginRecovery(ctx, f.db, BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"}); err != nil {
		t.Fatal(err)
	}
	match := func() error {
		_, err := asRuntime(t, f.db, func(runtime *gorm.DB) (MatchedPayout, error) {
			return MatchRecoveredPayout(ctx, runtime, MatchRecoveredPayoutRequest{
				WithdrawalID: f.payout, TxHash: paidHash, Operator: "alice", Reason: "the old database sent it"})
		})
		return err
	}
	written := `
		SELECT w.status || ' holds=' || (SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = w.id) ||
		       ' decisions=' || (SELECT count(*) FROM recovery_outflow_decisions WHERE withdrawal_id = w.id) ||
		       ' audits=' || (SELECT count(*) FROM audit_events WHERE target_id = w.id::text)
		  FROM withdrawals AS w WHERE w.id = ?`
	stop := testutil.FallBehindAtReservation(t, f.db)
	if refusal := requireRecoveryRefusal(t, match(), RecoveryScannerNotCurrent); !strings.Contains(refusal.Message,
		"nothing was written: run this command again in a few seconds") {
		t.Fatalf("the refusal does not say to retry: %s", refusal.Message)
	}
	if got := f.scalar(t, written, f.payout); got != "queued holds=0 decisions=0 audits=0" {
		t.Fatalf("the refused match left the payout %s", got)
	}
	stop()
	if err := match(); err != nil {
		t.Fatalf("the same match once the scanner is current: %v", err)
	}
	if got := f.scalar(t, written, f.payout); !strings.HasPrefix(got, "confirmed ") ||
		!strings.HasSuffix(got, " decisions=1 audits=1") {
		t.Fatalf("the retried match left the payout %s", got)
	}
}

// A family switched off during the recovery, or off at its point while the old instance ran it after: turned on after
// the accept, its lane would pay a payout the old database paid. While one there is not final, the accept waits for a
// scanner of its network, whatever the family's state.
func TestTheAcceptWaitsForTheScannerOfAFamilySwitchedOffWhileAPayoutThereIsNotFinal(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	begun, err := BeginRecovery(ctx, f.db, BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := SetRecoveryIndexFloor(ctx, f.db, SetRecoveryIndexFloorRequest{
		BlockchainID: f.network, Index: 3, Operator: "alice", Reason: "nothing issued after the point"}); err != nil {
		t.Fatal(err)
	}
	testutil.MustExec(t, f.db, `UPDATE chains SET is_active = FALSE
		WHERE id = (SELECT chain_id FROM blockchains WHERE id = ?)`, f.network)
	if blockers := f.blockers(t, begun.Hold); !strings.Contains(blockers,
		"the scanner of reconciliation resolution test (live:tron:canonical:v1) has not yet read") ||
		!strings.Contains(blockers, "its family is off") {
		t.Fatalf("the accept leaves out the scanner of a family switched off: %s", blockers)
	}
	// No live scanner at all where a payout is not final: nothing shows the network read.
	xrpl := xrplNetwork(t, f.db)
	unscanned := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, amount,
		                         destination_type, destination_address, fee_policy, status, requested_by, external_id)
		VALUES (?, ?, ?, 1, 'address', 'rf1BiGeXwwQoi8Z2ueFYTEXSwuJYfV2Jpn', 'normal',
		        'queued', 'recovery-test', gen_random_uuid()::text)`, unscanned, xrpl, nativeAssetID(t, f.db, xrpl))
	testutil.MustExec(t, f.db, `DELETE FROM chain_sync_checkpoints WHERE blockchain_id = ?`, xrpl)
	if blockers := f.blockers(t, begun.Hold); !strings.Contains(blockers,
		"no scanner reads XRPL recovery test, which holds a payout not yet final") {
		t.Fatalf("the accept passes a network nothing scans: %s", blockers)
	}
	f.landed(t, paidHash, recoveryDestination, "2.5", 1100000, 0)
	if _, err := asRuntime(t, f.db, func(runtime *gorm.DB) (MatchedPayout, error) {
		return MatchRecoveredPayout(ctx, runtime, MatchRecoveredPayoutRequest{
			WithdrawalID: f.payout, TxHash: paidHash, Operator: "alice", Reason: "the old database sent it"})
	}); err != nil {
		t.Fatalf("match: %v", err)
	}
	testutil.MustExec(t, f.db, `
		UPDATE withdrawals SET status = 'failed', failure_code = 'failed_by_operator', failure_message = 'a test',
		       next_attempt_at = NULL, completed_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE id = ?`, unscanned)
	// Nothing left to pay on either: a family off, or a network with no scanner, holds nothing.
	if _, err := asRuntime(t, f.db, func(runtime *gorm.DB) (RecoveryHold, error) {
		hold, _, err := AcceptRecovery(ctx, runtime, AcceptRecoveryRequest{Operator: "alice", Reason: "matched"})
		return hold, err
	}); err != nil {
		t.Fatalf("the accept with nothing left to pay on the family switched off: %v", err)
	}
}

// A Tron sweep or gas top-up signs for a payout's 60 seconds: with the family on, the accept waits for the
// first 5 minutes alone, as a payout's send does.
func TestATronAcceptWaitsOnlyThePayoutsMargin(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	begun, err := BeginRecovery(ctx, f.db, BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := SetRecoveryIndexFloor(ctx, f.db, SetRecoveryIndexFloorRequest{
		BlockchainID: f.network, Index: 3, Operator: "alice", Reason: "nothing issued after the point"}); err != nil {
		t.Fatal(err)
	}
	f.scannedThrough(t, "4 minutes 59 seconds")
	if blockers := f.blockers(t, begun.Hold); !strings.Contains(blockers, "has not yet read the blocks of the first 5 "+
		"minutes") {
		t.Fatalf("the accept before the scanner read the first 5 minutes: %s", blockers)
	}
	f.scannedThrough(t, "5 minutes 1 second")
	if _, err := asRuntime(t, f.db, func(runtime *gorm.DB) (RecoveryHold, error) {
		hold, _, err := AcceptRecovery(ctx, runtime, AcceptRecoveryRequest{Operator: "alice", Reason: "read"})
		return hold, err
	}); err != nil {
		t.Fatalf("the Tron accept once its scanner read the first 5 minutes, its family on: %v", err)
	}
}

// A node whose block times run ahead names the recovery's first minutes read early: the accept waits for them by the
// database clock too, naming the scanner it waits on.
func TestTheAcceptWaitsTheFirstMinutesByTheDatabaseClockToo(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
	if _, err := BeginRecovery(ctx, f.db, BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"}); err != nil {
		t.Fatal(err)
	}
	if _, err := SetRecoveryIndexFloor(ctx, f.db, SetRecoveryIndexFloorRequest{
		BlockchainID: f.network, Index: 3, Operator: "alice", Reason: "nothing issued after the point"}); err != nil {
		t.Fatal(err)
	}
	testutil.MustExec(t, f.db, `
		UPDATE chain_blocks SET block_time = (SELECT opened_at FROM recovery_holds WHERE accepted_at IS NULL)
		                                     + interval '10 minutes'
		 WHERE id IN (SELECT last_block_id FROM chain_sync_checkpoints)`)
	testutil.MustExec(t, f.db, `
		UPDATE chain_sync_checkpoints SET last_successful_scan_at = clock_timestamp(),
		       node_heads_observed_at = clock_timestamp()`)
	accept := func() error {
		_, err := asRuntime(t, f.db, func(runtime *gorm.DB) (RecoveryHold, error) {
			hold, _, err := AcceptRecovery(ctx, runtime, AcceptRecoveryRequest{Operator: "alice", Reason: "read"})
			return hold, err
		})
		return err
	}
	if refusal := requireRecoveryRefusal(t, accept(), RecoveryNotSettled); !strings.Contains(refusal.Message,
		"(live:tron:canonical:v1) has not yet read the blocks of the first 5 minutes") {
		t.Fatalf("the accept at once after the opening names no scanner behind: %s", refusal.Message)
	}
	f.scanned(t)
	if err := accept(); err != nil {
		t.Fatalf("the accept once the first minutes passed by the database clock: %v", err)
	}
}

// A recovery the api opened reaches back to its last start, before the point restored to: a payout that failed before
// it opened may be the old database's own failure, which nothing pays, so the operator dates it. On a declared recovery
// any failure in its reach was made here, unless it closed one the api opened and took over its reach.
func TestAPayoutFailedBeforeTheApiOpenedTheRecoveryIsLeftForTheOperatorToDate(t *testing.T) {
	for _, opened := range []string{"api", "recovery-begin", "api, then recovery-begin"} {
		declared := opened == "recovery-begin"
		f := newRecoveryFixture(t)
		ctx := context.Background()
		failed := f.overduePayout(t)
		// Failed an hour ago: by the old database before the point, or here after it.
		testutil.MustExec(t, f.db, `
			UPDATE withdrawals SET status = 'failed', failure_code = 'failed_by_operator', failure_message = 'a test',
			       next_attempt_at = NULL, completed_at = now() - interval '1 hour',
			       updated_at = now()
			 WHERE id = ?`, failed)
		if !declared {
			f.restore(t)
			testutil.MustExec(t, f.db, `UPDATE database_identities SET recorded_at = now() - interval '2 hours'`)
			if hold, err := GuardDatabaseIdentity(ctx, f.db); err != nil || hold == nil {
				t.Fatalf("the guard opened %+v (%v)", hold, err)
			}
		}
		if opened != "api" {
			if _, err := BeginRecovery(ctx, f.db, BeginRecoveryRequest{RecoveryPoint: time.Now().Add(-90 * time.Minute),
				Operator: "bob", Reason: "restored"}); err != nil {
				t.Fatal(err)
			}
		}
		f.landed(t, paidHash, f.family.destination, "1", 1100000, 0)
		var status strings.Builder
		if err := PrintRecoveryStatus(ctx, f.db, &status); err != nil {
			t.Fatal(err)
		}
		_, err := RecordRecoveredOutflow(ctx, f.db, RecordRecoveredOutflowRequest{
			BlockchainID: f.network, TxHash: paidHash, Operator: "alice", Reason: "a merchant's request again"})
		refusal := requireRecoveryRefusal(t, err, RecoveryTransferPaysPayout)
		for _, said := range []string{status.String(), refusal.Message} {
			if dated := strings.Contains(said, "if before, the old database failed it"); dated == declared ||
				!strings.Contains(said, failed.String()) {
				t.Errorf("opened by %s: the failure inside the reach is named %s:\n%s", opened,
					map[bool]string{true: "for the operator to date", false: "as paid twice"}[dated], said)
			}
		}
	}
}

// Its family switched off, or no live scanner at all: nothing shows the old database did not pay the payout.
func TestFailPayoutWaitsForAScannerThatDoesNotRun(t *testing.T) {
	f := newRecoveryFixture(t)
	payout := f.overduePayout(t)
	if _, err := BeginRecovery(context.Background(), f.db, BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"}); err != nil {
		t.Fatal(err)
	}
	testutil.MustExec(t, f.db, `UPDATE chains SET is_active = FALSE
		WHERE id = (SELECT chain_id FROM blockchains WHERE id = ?)`, f.network)
	_, err := failPayoutAsRuntime(t, f.db, failRequest(t, f.db, payout))
	refusedFailPayout(t, err, FailPayoutRecoveryUnsettled, "has not yet read the blocks of the first 5 minutes")
	testutil.MustExec(t, f.db, `DELETE FROM chain_sync_checkpoints WHERE blockchain_id = ?`, f.network)
	_, err = failPayoutAsRuntime(t, f.db, failRequest(t, f.db, payout))
	refusedFailPayout(t, err, FailPayoutRecoveryUnsettled, "the scanner of reconciliation resolution test has not yet",
		"or does not run here")
	if got := payoutAfterDoor(t, f.db, payout); got != "queued/-/false events=0 audits=0 case=none" {
		t.Fatalf("a refused Fail payout left the payout %s", got)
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
	refusedFailPayout(t, <-done, FailPayoutRecoveryUnsettled, "has not yet read the blocks of the first 5 minutes")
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
	if _, err := BeginRecovery(ctx, f.db, BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"}); err != nil {
		t.Fatal(err)
	}
	if _, err := SetRecoveryIndexFloor(ctx, f.db, SetRecoveryIndexFloorRequest{
		BlockchainID: f.network, Index: 3, Operator: "alice", Reason: "nothing issued after the point"}); err != nil {
		t.Fatal(err)
	}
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
	named := "by owner@example.test (the backup before the deploy): no lane claims a payout until it is released on " +
		"the console's Payouts page"
	if out := terminal("recovery-accept", "-operator", "alice", "-reason", "done"); !strings.Contains(out, named) {
		t.Fatalf("the accept does not name the hold on payout sends:\n%s", out)
	}
	if out := terminal("recovery-status"); !strings.Contains(out, named) ||
		!strings.Contains(out, "No recovery is open; sweeps and deposit addresses run.") {
		t.Fatalf("recovery-status after the accept:\n%s", out)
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
	ctx := context.Background()
	transfer := f.landed(t, paidHash, recoveryDestination, "2.5", 1100000, 0)
	testutil.MustExec(t, f.db, `UPDATE chain_transactions SET recipient_address = NULL WHERE id = ?`, transfer)
	if _, err := BeginRecovery(ctx, f.db, BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"}); err != nil {
		t.Fatal(err)
	}
	var status strings.Builder
	if err := PrintRecoveryStatus(ctx, f.db, &status); err != nil {
		t.Fatal(err)
	}
	listed := ""
	for line := range strings.SplitSeq(status.String(), "\n") {
		if strings.Contains(line, paidHash) && strings.Contains(line, " moved ") {
			listed = line
		}
	}
	if !strings.HasSuffix(listed, " to "+recoveryDestination) {
		t.Fatalf("recovery-status does not name whom the transfer paid: %q\n%s", listed, status.String())
	}
}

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

// recovery-status names a deposit address's spend no sweep of ours signed: a sweep is a withdrawal, and its intent
// names its transaction as a payout's does.
func TestRecoveryStatusNamesOnlyTheDepositSpendsNoSweepOfOursSigned(t *testing.T) {
	f := newRecoveryFixture(t)
	ctx := context.Background()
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
	if _, err := BeginRecovery(ctx, f.db, BeginRecoveryRequest{
		RecoveryPoint: time.Now().Add(-time.Minute), Operator: "bob", Reason: "restored"}); err != nil {
		t.Fatal(err)
	}
	var status strings.Builder
	if err := PrintRecoveryStatus(ctx, f.db, &status); err != nil {
		t.Fatal(err)
	}
	_, listed, found := strings.Cut(status.String(), "Deposit addresses spent by a transaction no sweep here names")
	if !found || !strings.Contains(listed, theirsHash) {
		t.Fatalf("the deposit address's spend no sweep of ours signed is not named:\n%s", status.String())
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
