package outbound

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	kindsTreasury    = "TLa2f6VPqDgRE67v1736s7bJ8Ray5wYjU7"
	kindsDestination = "TQ5NMqJjhpQGK7YJbESKtNCo86PJ89ujio"
	kindsToken       = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
)

// A Tron network as the kind-aware core sees it: 100 TRX and 100 of a token posted, a healthy scanner, a bound
// treasury and both assets swept by policy. The lane is a fake: each test claims, signs, sends and settles itself.
type kindsFixture struct {
	db                          *gorm.DB
	store                       *Store
	network, native, token      uuid.UUID
	nativeAccount, tokenAccount uuid.UUID
	position                    int64
}

func newKindsFixture(t *testing.T) *kindsFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	f := &kindsFixture{db: db, network: uuid.New(), token: uuid.New(), position: 1}
	suffix := f.network.String()[:8]
	coin, chain, tokenCoin := uuid.New(), uuid.New(), uuid.New()
	testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Tronix', 'TRX')`,
		coin, "trx-"+suffix)
	testutil.MustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active) VALUES (?, ?, 'Tron', 'TRX', ?, true)`,
		chain, "tron-"+suffix, coin)
	testutil.MustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network) VALUES (?, ?, 'kinds test', 'TRX', ?)`,
		f.network, chain, string(models.TronTestnetNile))
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: f.network, Namespace: "tron", Reference: "0x" + suffix,
		NativeDecimals: 6, RequiredConfirmations: 1, SweepEnabled: true,
		ProvisioningReason: "kinds test", VerificationSource: "test",
	}}, "kinds-test"); err != nil {
		t.Fatalf("provision the network: %v", err)
	}
	f.native = provisioning.DeriveCanonicalAssetID(f.network, "native")
	testutil.MustExec(t, db, `
		INSERT INTO chain_signer_bindings (
			blockchain_id, signer_profile, derivation_scheme, coin_type, main_address, main_derivation_path,
			activated_at, created_by, change_reason, created_at
		) VALUES (?, 'tron-local', 'bip44', 195, ?, 'm/44''/195''/0''/0/0', now(), 'kinds-test', 'test', now())`,
		f.network, kindsTreasury)
	testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Tether', 'USDT')`,
		tokenCoin, "usdt-"+suffix)
	testutil.MustExec(t, db, `
		INSERT INTO chain_assets (
			id, blockchain_id, coin_id, asset_key, standard, amount_model, decimals, identity, registered_revision
		) VALUES (?, ?, ?, ?, 'tron_trc20', 'atomic_integer', 6, jsonb_build_object('contract_address', ?::text), 1)`,
		f.token, f.network, tokenCoin, "tron:trc20:"+kindsToken, kindsToken)
	testutil.MustExec(t, db, `
		INSERT INTO chain_asset_states (
			chain_asset_id, blockchain_id, state, deposit_enabled, withdraw_enabled, sweep_enabled,
			allowlist_revision, verified_position, verification
		) VALUES (?, ?, 'active', true, true, true, 1, 0, '{"source":"test"}'::jsonb)`, f.token, f.network)
	f.nativeAccount, f.tokenAccount = f.fund(t, f.native), f.fund(t, f.token)
	for _, asset := range []uuid.UUID{f.native, f.token} {
		testutil.MustExec(t, db, `
			INSERT INTO chain_sweep_policies (chain_asset_id, blockchain_id, minimum_sweep_amount, retain_amount,
			       created_by, change_reason)
			VALUES (?, ?, 0.000001, 0, 'kinds-test', 'test')`, asset, f.network)
	}
	block := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status, finality)
		VALUES (?, ?, 1, ?, ?, now(), 'canonical', 'finalized')`, block, f.network, kindsHash(1), kindsHash(0))
	testutil.MustExec(t, db, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, next_position, last_block_id, last_block_hash, allowlist_revision, version,
			observed_position, observed_hash, node_heads_observed_at, last_successful_scan_at, scanner_stale,
			scanner_lag
		) VALUES (?, ?, 'live:tron:canonical:v1', 2, ?, ?, 1, 1, 1, ?, now(), now(), false, 0)`,
		uuid.New(), f.network, block, kindsHash(1), kindsHash(1))
	store, err := NewStore(db, Lane{Name: "kinds", Namespace: "tron", Protocol: "tron"})
	if err != nil {
		t.Fatal(err)
	}
	f.store = store
	return f
}

// A block or transaction hash as the Tron scanner spells it: bare lowercase hex, the number in its first bytes.
func kindsHash(number int64) string {
	return strings.Repeat("0", 48) + hex.EncodeToString(big.NewInt(number).FillBytes(make([]byte, 8)))
}

// The project's account of the asset, 100 posted by an operator's adjustment.
func (f *kindsFixture) fund(t *testing.T, asset uuid.UUID) uuid.UUID {
	t.Helper()
	account, audit := uuid.New(), uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO project_asset_accounts (id, blockchain_id, chain_asset_id, status, metadata)
		VALUES (?, ?, ?, 'active', '{"kinds_test":true}'::jsonb)`, account, f.network, asset)
	testutil.MustExec(t, f.db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at, created_at)
		VALUES (?, 'system', 'kinds-test', 'balance.seed', 'project_asset_account', ?, '{}'::jsonb, now(), now())`,
		audit, account.String())
	testutil.MustExec(t, f.db, `
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, blockchain_id, chain_asset_id, direction, amount, raw_amount, role,
			source_type, audit_event_id, created_by, effective_at, created_at
		) VALUES (?, ?, ?, ?, 'credit', 100, '100', 'adjustment', 'operator_adjustment', ?, 'kinds-test', now(), now())`,
		uuid.New(), account, f.network, asset, audit)
	return account
}

func (f *kindsFixture) account(asset uuid.UUID) uuid.UUID {
	if asset == f.token {
		return f.tokenAccount
	}
	return f.nativeAccount
}

// A customer address requesting both assets; returns its wallet id and address.
func (f *kindsFixture) depositWallet(t *testing.T) (uuid.UUID, string) {
	t.Helper()
	wallet := testutil.SeedDepositWallet(t, f.db, f.network, "kinds-"+uuid.NewString()[:8], f.native, f.token)
	return wallet, f.text(t, `SELECT address FROM deposit_wallets WHERE id = ?`, wallet)
}

type kindsRow struct {
	kind                  models.WithdrawalKind
	asset, source, after  uuid.UUID
	amount, destination   string
	sourceAddress, maxFee string
	attempts              int
}

// A queued withdrawal at its asset's current revision; created now, so rows queue in the order they are written.
func (f *kindsFixture) insert(t *testing.T, db *gorm.DB, row kindsRow) uuid.UUID {
	t.Helper()
	id := uuid.New()
	nullable := func(value uuid.UUID) any {
		if value == uuid.Nil {
			return nil
		}
		return value
	}
	text := func(value string) any {
		if value == "" {
			return nil
		}
		return value
	}
	testutil.MustExec(t, db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, allowlist_revision, kind, source_wallet_id, source_address,
			max_fee_atomic, after_withdrawal_id, amount, raw_amount, destination_type, destination_address,
			fee_policy, status, attempt_count, requested_by, created_at, updated_at, external_id
		) SELECT ?, state.blockchain_id, state.chain_asset_id, state.allowlist_revision, ?, ?, ?,
		         ?::numeric, ?, ?::numeric, ?, 'address', ?, 'normal', 'queued', ?, 'kinds-test',
		         clock_timestamp(), clock_timestamp(), CASE WHEN ? = 'payout' THEN gen_random_uuid()::text END
		    FROM chain_asset_states AS state WHERE state.chain_asset_id = ?`,
		id, string(row.kind), nullable(row.source), text(row.sourceAddress), text(row.maxFee), nullable(row.after),
		row.amount, row.amount, row.destination, row.attempts, string(row.kind), row.asset)
	return id
}

func (f *kindsFixture) payout(t *testing.T, asset uuid.UUID, amount string) uuid.UUID {
	t.Helper()
	return f.insert(t, f.db, kindsRow{kind: models.WithdrawalKindPayout, asset: asset, amount: amount,
		destination: kindsDestination})
}

func (f *kindsFixture) sweep(t *testing.T, asset, wallet uuid.UUID, address, amount string) uuid.UUID {
	t.Helper()
	return f.insert(t, f.db, kindsRow{kind: models.WithdrawalKindSweep, asset: asset, amount: amount,
		source: wallet, sourceAddress: address, maxFee: "2000000", destination: kindsTreasury})
}

// A gas top-up commits only with the token sweep that waits on it.
func (f *kindsFixture) topUp(t *testing.T, wallet uuid.UUID, address, amount string) (topUp, sweep uuid.UUID) {
	t.Helper()
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		topUp = f.insert(t, tx, kindsRow{kind: models.WithdrawalKindGasTopUp, asset: f.native, amount: amount,
			destination: address})
		sweep = f.insert(t, tx, kindsRow{kind: models.WithdrawalKindSweep, asset: f.token, amount: "5",
			source: wallet, sourceAddress: address, maxFee: "2000000", destination: kindsTreasury, after: topUp})
		return nil
	}); err != nil {
		t.Fatalf("queue the gas top-up and its sweep: %v", err)
	}
	return topUp, sweep
}

// A lane's load: the row is admitted only through the execution source.
func admitted(tx *gorm.DB, lease Lease) error {
	var one int64
	result := tx.Raw(`SELECT 1`+ExecutionSource(""), ExecutionArgs(lease)...).Scan(&one)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrNotAdmitted
	}
	return nil
}

func (f *kindsFixture) claimOn(store *Store, sweeps bool) (Lease, error) {
	return store.Claim(context.Background(), "kinds-lane", []uuid.UUID{f.network}, time.Minute,
		ClaimOptions{Sweeps: sweeps}, admitted)
}

func (f *kindsFixture) claim(t *testing.T, sweeps bool) Lease {
	t.Helper()
	lease, err := f.claimOn(f.store, sweeps)
	if err != nil {
		t.Fatalf("claim (sweeps %t): %v", sweeps, err)
	}
	return lease
}

func exact(t *testing.T, value string) ledger.ExactAmount {
	t.Helper()
	amount, err := ledger.ParseExactAmount(value)
	if err != nil {
		t.Fatal(err)
	}
	return amount
}

// What the row's own instance signs: its kind's key, its principal held unless a sweep, and fee TRX held.
func (f *kindsFixture) signedFor(t *testing.T, lease Lease, fee string) Signed {
	t.Helper()
	var row struct {
		Kind   string     `gorm:"column:kind"`
		Source *uuid.UUID `gorm:"column:source_wallet_id"`
		Asset  uuid.UUID  `gorm:"column:chain_asset_id"`
		Amount string     `gorm:"column:amount"`
	}
	if err := f.db.Raw(`SELECT kind, source_wallet_id, chain_asset_id, amount::text AS amount FROM withdrawals
		WHERE id = ?`, lease.WithdrawalID).Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	wire := make([]byte, 32)
	if _, err := rand.Read(wire); err != nil {
		t.Fatal(err)
	}
	signed := Signed{
		Wire: wire, TxHash: hex.EncodeToString(wire), Identity: map[string]any{"kinds_test": true},
		Fee:          Hold{Purpose: "network_fee", AccountID: f.nativeAccount, AssetID: f.native, Amount: exact(t, fee)},
		KeyReference: TreasuryKeyReference(f.network),
	}
	if row.Kind == string(models.WithdrawalKindSweep) {
		signed.KeyReference = DepositKey{WalletID: *row.Source}.Reference()
	} else {
		signed.Principal = Hold{Purpose: "principal", AccountID: f.account(row.Asset), AssetID: row.Asset,
			Amount: exact(t, row.Amount)}
	}
	return signed
}

// The amount in sun: TRX has six decimals.
func sun(t *testing.T, value string) *big.Int {
	t.Helper()
	atomic, err := exact(t, value).AtomicUnits(6)
	if err != nil {
		t.Fatal(err)
	}
	return atomic
}

func (f *kindsFixture) prepareOn(t *testing.T, store *Store, lease Lease, signed Signed) (Prepared, error) {
	t.Helper()
	return store.Prepare(context.Background(), lease, PrepareOptions{
		ProviderID: "kinds-node", LedgerFee: sun(t, signed.Fee.Amount.String()),
	}, func(*gorm.DB, time.Time) (Signed, error) { return signed, nil })
}

// Signed, held and accepted by the node: the row is broadcast.
func (f *kindsFixture) send(t *testing.T, store *Store, lease Lease, fee string) Prepared {
	t.Helper()
	prepared, err := f.prepareOn(t, store, lease, f.signedFor(t, lease, fee))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := store.Broadcast(context.Background(), prepared, HoldInSigning, 0,
		func(context.Context, []byte) (SendOutcome, string, error) { return SendAccepted, "kinds-node", nil },
	); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	return prepared
}

// The scanner's record of the transaction its withdrawal signed: confirmed, its fee charged at the payer, and on
// success the transfer the withdrawal made.
func (f *kindsFixture) land(t *testing.T, txHash, payer, fee string, succeeded bool) uuid.UUID {
	t.Helper()
	transaction := f.confirm(t, txHash, payer, fee, succeeded)
	if succeeded {
		testutil.RecordPayoutTransfer(t, f.db, transaction)
	}
	return transaction
}

// A confirmed transaction with its fee charged at the payer and nothing else recorded.
func (f *kindsFixture) confirm(t *testing.T, txHash, payer, fee string, succeeded bool) uuid.UUID {
	t.Helper()
	f.position++
	block, transaction := uuid.New(), uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status, finality)
		VALUES (?, ?, ?, ?, ?, now(), 'canonical', 'finalized')`,
		block, f.network, f.position, kindsHash(f.position), kindsHash(f.position-1))
	var policy struct {
		ID       uuid.UUID `gorm:"column:policy_id"`
		Required int       `gorm:"column:required_confirmation_count"`
		Version  int       `gorm:"column:version"`
	}
	if err := f.db.Raw(`
		SELECT head.policy_id, policy.required_confirmation_count, policy.version
		  FROM confirmation_policy_heads AS head JOIN confirmation_policies AS policy ON policy.id = head.policy_id
		 WHERE head.blockchain_id = ?`, f.network).Scan(&policy).Error; err != nil {
		t.Fatal(err)
	}
	atomic := sun(t, fee)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state, succeeded,
			sender_address, fee, raw_fee, effective_policy_id, effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count, remaining_confirmation_count, progress_percent,
			confirmed_at, confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, 'confirmed', ?, ?, ?::numeric, ?, ?, ?, 'count', ?, ?, 0, 100, now(), now(), false,
			now(), now())`,
		transaction, f.network, txHash, block, f.position, kindsHash(f.position), succeeded, payer, fee,
		atomic.String(), policy.ID, policy.Version, policy.Required, policy.Required)
	if atomic.Sign() > 0 {
		event := uuid.New()
		testutil.MustExec(t, f.db, `
			INSERT INTO chain_events (
				id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id, event_key, tx_id,
				event_kind, source, status, finality, allowlist_revision, event_time, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'tron_transaction_fee', 'node', 'canonical', 'finalized', 1, now(), now(),
				now())`,
			event, f.network, block, f.position, kindsHash(f.position), transaction, "tron:"+txHash+":fee", txHash)
		testutil.MustExec(t, f.db, `
			INSERT INTO chain_effects (
				id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind
			) VALUES (?, ?, ?, ?, 0, ?, ?, -?::numeric, ?, 'fee')`,
			uuid.New(), f.network, event, "payer:"+payer, f.native, payer, fee, "-"+atomic.String())
	}
	return transaction
}

// The scanner's posting of the transaction's fee, as materialisation writes it once the transaction is ours.
func (f *kindsFixture) postFee(t *testing.T, transaction uuid.UUID) {
	t.Helper()
	testutil.MustExec(t, f.db, `
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, blockchain_id, chain_asset_id, direction, amount, raw_amount, role,
			source_type, chain_effect_id, created_by, effective_at, created_at
		) SELECT gen_random_uuid(), ?, effect.blockchain_id, effect.chain_asset_id, 'debit', -effect.amount,
		         trim_scale(-effect.amount)::text, 'network_fee', 'chain_effect', effect.id, 'kinds-test', now(), now()
		    FROM chain_effects AS effect JOIN chain_events AS event ON event.id = effect.event_id
		   WHERE event.chain_transaction_id = ? AND effect.kind = 'fee'`, f.nativeAccount, transaction)
}

func (f *kindsFixture) settle() error {
	return f.store.SettleNext(context.Background(), "kinds-settler", "the kinds test transaction failed")
}

func (f *kindsFixture) count(t *testing.T, query string, args ...any) int64 {
	t.Helper()
	var count int64
	if err := f.db.Raw(query, args...).Scan(&count).Error; err != nil {
		t.Fatalf("count: %v", err)
	}
	return count
}

func (f *kindsFixture) text(t *testing.T, query string, args ...any) string {
	t.Helper()
	var value string
	if err := f.db.Raw(query, args...).Row().Scan(&value); err != nil {
		t.Fatalf("read: %v", err)
	}
	return value
}
