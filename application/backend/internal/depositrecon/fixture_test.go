package depositrecon

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/ledger"
	"fiatless/internal/testutil"
	"fiatless/pkg/httpclient"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

func TestMain(m *testing.M) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		fmt.Fprintln(os.Stderr, "failed to start shared postgres:", err)
		os.Exit(1)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

const (
	treasuryAddress = "0xdb3D8F08b815FA39900935C33A337Ac6BfbbcAbA"
	depositAddress  = "0x2D23690a2960674D90E421DC123ed6FF022d5102"
	tokenContract   = "0xaA8E23Fb1079EA71e0a56F48a2aA51851D8433D0"
)

// An EVM network as ingestion leaves it: a treasury, one active deposit wallet that requested the token, and a live
// checkpoint. Effects store the address lowercase, as the writer does.
type fixture struct {
	db                *gorm.DB
	network           uuid.UUID
	native, token     uuid.UUID
	policyID          uuid.UUID
	policyVersion     int
	confirmations     int64
	metaID            uuid.UUID
	deposit           uuid.UUID
	scanned           int64
	movements, wallet int
}

func blockHash(position int64) string { return fmt.Sprintf("0x%064x", position+0xb10c) }

func seed(t *testing.T) *fixture { return seedConfirming(t, 1) }

// As seed, under a count policy that confirms a deposit this many blocks deep.
func seedConfirming(t *testing.T, confirmations int64) *fixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	f := &fixture{
		db: db, network: uuid.New(), token: uuid.New(), metaID: uuid.New(), scanned: -1, confirmations: confirmations,
	}
	f.native = provisioning.DeriveCanonicalAssetID(f.network, "native")
	coinID, tokenCoinID, chainID, suffix := uuid.New(), uuid.New(), uuid.New(), f.network.String()[:8]
	testutil.MustExec(t, db, `
		INSERT INTO coins (id, code, name, symbol, is_active)
		VALUES (?, ?, 'Recon Coin', 'RCN', true), (?, ?, 'Recon Token', 'RTK', true)`,
		coinID, "rcn-"+suffix, tokenCoinID, "rtk-"+suffix)
	testutil.MustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Recon Chain', 'RCN', ?, true)`, chainID, "eip155-"+suffix, coinID)
	testutil.MustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'Deposit reconciliation test', 'RCN', 'testnet')`, f.network, chainID)
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: f.network, Namespace: "eip155", Reference: "11155111", NativeDecimals: 18,
		RequiredConfirmations: confirmations, ProvisioningReason: "deposit reconciliation test", VerificationSource: "test",
	}}, "deposit-reconciliation-test"); err != nil {
		t.Fatalf("provision the network: %v", err)
	}
	if err := db.Raw(`
		SELECT head.policy_id, policy.version
		  FROM confirmation_policy_heads AS head JOIN confirmation_policies AS policy ON policy.id = head.policy_id
		 WHERE head.blockchain_id = ?`, f.network).Row().Scan(&f.policyID, &f.policyVersion); err != nil {
		t.Fatalf("load the confirmation policy: %v", err)
	}
	testutil.MustExec(t, db, `
		INSERT INTO chain_assets (
			id, blockchain_id, asset_key, standard, amount_model, decimals, identity, registered_revision, coin_id
		) VALUES (?, ?, ?, 'evm_erc20', 'atomic_integer', 6, jsonb_build_object('contract_address', ?::text), 1, ?)`,
		f.token, f.network, "evm_erc20:"+strings.ToLower(tokenContract), strings.ToLower(tokenContract), tokenCoinID)
	testutil.MustExec(t, db, `
		INSERT INTO chain_asset_states (
			chain_asset_id, blockchain_id, state, allowlist_revision, verified_position, verification, deposit_enabled
		) VALUES (?, ?, 'active', 1, 0, '{"source":"test"}', true)`, f.token, f.network)
	testutil.MustExec(t, db, `INSERT INTO wallet_meta (id, main_wallet, blockchain_id) VALUES (?, ?, ?)`,
		f.metaID, treasuryAddress, f.network)
	testutil.MustExec(t, db, `
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, 0, 'm/44h/60h/0h/0/0', now(), now())`, uuid.New(), treasuryAddress, f.metaID)
	f.deposit = f.addDepositWallet(t, depositAddress, "completed")
	return f
}

// An active wallet, as allocation leaves it (its deposit and wallet ids are one), that requested the token.
func (f *fixture) addDepositWallet(t *testing.T, address, history string) uuid.UUID {
	t.Helper()
	return f.addDepositWalletWithID(t, uuid.New(), address, history)
}

func (f *fixture) addDepositWalletWithID(t *testing.T, id uuid.UUID, address, history string) uuid.UUID {
	t.Helper()
	f.wallet++
	testutil.MustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, now(), now())`, id, address, f.metaID, f.wallet, fmt.Sprintf("m/44h/60h/0h/0/%d", f.wallet))
	testutil.MustExec(t, f.db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, requested_address_type, actual_address_type, address, status,
			next_attempt_at, completed_at, requested_by, history_sync_status, history_sync_completed_at
		) VALUES (?, ?, ?, ?, 'default', 'default', ?, 'active', NULL, now(), 'recon test', ?,
		          CASE WHEN ? = 'completed' THEN now() END)`,
		id, f.network, id, fmt.Sprintf("customer-%d", f.wallet), address, history, history)
	testutil.MustExec(t, f.db, `
		INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision)
		SELECT ?, blockchain_id, chain_asset_id, allowlist_revision FROM chain_asset_states WHERE chain_asset_id = ?`,
		id, f.token)
	return id
}

// count more active wallets that requested the token, nothing ever recorded at them, inserted at once.
func (f *fixture) addQuietWallets(t *testing.T, count int) {
	t.Helper()
	testutil.MustExec(t, f.db, `
		WITH made AS (
		    INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
		    SELECT gen_random_uuid(), '0x' || lpad(to_hex(n), 40, '0'), ?, n + 1000, 'm/44h/60h/0h/0/' || (n + 1000),
		           now(), now()
		      FROM generate_series(1, ?) AS n
		    RETURNING id, address)
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, requested_address_type, actual_address_type, address, status,
			next_attempt_at, completed_at, requested_by, history_sync_status, history_sync_completed_at
		) SELECT id, ?, id, 'quiet-' || address, 'default', 'default', address, 'active', NULL, now(), 'recon test',
		         'completed', now() FROM made`, f.metaID, count, f.network)
	testutil.MustExec(t, f.db, `
		INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision)
		SELECT deposit.id, deposit.blockchain_id, ?, 1 FROM deposit_wallets AS deposit
		 WHERE deposit.blockchain_id = ? AND deposit.external_id LIKE 'quiet-%'`, f.token, f.network)
}

// The scanner through position, every block canonical.
func (f *fixture) scanThrough(t *testing.T, position int64) {
	t.Helper()
	for next := f.scanned + 1; next <= position; next++ {
		testutil.MustExec(t, f.db, `
			INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status, finality)
			VALUES (?, ?, ?, ?, ?, now(), 'canonical', 'provisional')`,
			uuid.New(), f.network, next, blockHash(next), blockHash(next-1))
	}
	f.scanned = max(f.scanned, position)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, next_position, last_block_id, last_block_hash, allowlist_revision, version,
			observed_position, observed_hash, finalized_position, finalized_hash,
			node_heads_observed_at, last_successful_scan_at, scanner_stale, scanner_lag
		) SELECT ?, ?, 'live:eip155:canonical:v1', ? + 1, id, block_hash, 1, 1, ?, block_hash, ?, block_hash,
		         now(), now(), false, 0
		    FROM chain_blocks WHERE blockchain_id = ? AND position = ? AND status = 'canonical'
		ON CONFLICT (blockchain_id, stream) DO UPDATE
		   SET next_position = EXCLUDED.next_position, last_block_id = EXCLUDED.last_block_id,
		       last_block_hash = EXCLUDED.last_block_hash, observed_position = EXCLUDED.observed_position,
		       observed_hash = EXCLUDED.observed_hash, finalized_position = EXCLUDED.finalized_position,
		       finalized_hash = EXCLUDED.finalized_hash`,
		uuid.New(), f.network, f.scanned, f.scanned, f.scanned, f.network, f.scanned)
}

// A movement of amount (asset units) at address in the block at position, confirmed or still detected, as a history
// walk observes one.
func (f *fixture) movement(t *testing.T, position int64, asset uuid.UUID, address, amount string, confirmed bool) uuid.UUID {
	t.Helper()
	return f.movementIn(t, f.db, position, asset, address, amount, confirmed)
}

// As movement, written through db: a transaction the test holds open.
func (f *fixture) movementIn(
	t *testing.T, db *gorm.DB, position int64, asset uuid.UUID, address, amount string, confirmed bool,
) uuid.UUID {
	t.Helper()
	txID, eventID := f.transactionIn(t, db, position, confirmed)
	testutil.MustExec(t, db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind
		) VALUES (?, ?, ?, 'fixture:0', 0, ?, ?, ?::numeric, ?, 'balance_delta')`,
		uuid.New(), f.network, eventID, asset, strings.ToLower(address), amount, amount)
	return txID
}

// A transaction in the block at position and its one event, with no effect yet.
func (f *fixture) transactionIn(t *testing.T, db *gorm.DB, position int64, confirmed bool) (uuid.UUID, uuid.UUID) {
	t.Helper()
	f.movements++
	hash := fmt.Sprintf("0x%062x%02d", position, f.movements)
	txID, eventID := uuid.New(), uuid.New()
	state, status, finality, current, remaining, progress, confirmedAt := "detected", "observed", "provisional",
		int64(0), f.confirmations, 0, "NULL"
	if confirmed {
		state, status, finality, current, remaining, progress, confirmedAt = "confirmed", "canonical", "confirmed",
			f.confirmations, 0, 100, "now()"
	}
	testutil.MustExec(t, db, fmt.Sprintf(`
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash,
			state, succeeded, effective_policy_id, effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count, remaining_confirmation_count,
			progress_percent, required_position, confirmed_at, confirmation_calculated_at, scanner_stale, scanner_lag,
			created_at, updated_at
		) SELECT ?, ?, ?, id, position, block_hash, ?, true, ?, ?, 'count', ?, ?, ?, ?, position + ? - 1, %s, now(),
		         false, 0, now(), now()
		    FROM chain_blocks WHERE blockchain_id = ? AND position = ? AND status = 'canonical'`, confirmedAt),
		txID, f.network, hash, state, f.policyID, f.policyVersion, f.confirmations, current, remaining, progress,
		f.confirmations, f.network, position)
	testutil.MustExec(t, db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
			event_key, tx_id, event_kind, source, status, finality, allowlist_revision, event_time
		) SELECT ?, ?, id, position, block_hash, ?, ?, ?, 'recon_fixture_transfer', 'node', ?, ?, 1, now()
		    FROM chain_blocks WHERE blockchain_id = ? AND position = ? AND status = 'canonical'`,
		eventID, f.network, txID, "fixture:"+hash, hash, status, finality, f.network, position)
	return txID, eventID
}

// As the live scanner writes a movement it has not confirmed yet: the event canonical, the transaction detected.
func (f *fixture) live(t *testing.T, txID uuid.UUID) {
	t.Helper()
	testutil.MustExec(t, f.db, `UPDATE chain_events SET status = 'canonical' WHERE chain_transaction_id = ?`, txID)
}

// A detected movement confirms where it was included.
func (f *fixture) confirm(t *testing.T, txID uuid.UUID) {
	t.Helper()
	testutil.MustExec(t, f.db, `
		UPDATE chain_transactions
		   SET state = 'confirmed', current_confirmation_count = required_confirmation_count,
		       remaining_confirmation_count = 0, progress_percent = 100, confirmed_at = now(), updated_at = now()
		 WHERE id = ?`, txID)
	testutil.MustExec(t, f.db, `
		UPDATE chain_events SET status = 'canonical', finality = 'confirmed' WHERE chain_transaction_id = ?`, txID)
}

// Whether the wallet's latest pair was compared.
func (f *fixture) compared(t *testing.T, wallet, asset uuid.UUID) bool {
	t.Helper()
	var compared bool
	if err := f.db.Raw(`
		SELECT compared_at IS NOT NULL FROM deposit_balance_readings WHERE deposit_wallet_id = ? AND chain_asset_id = ?`,
		wallet, asset).Row().Scan(&compared); err != nil {
		t.Fatalf("read the pair: %v", err)
	}
	return compared
}

// Every reading, failed read and effect recorded so far is older by this much.
func (f *fixture) age(t *testing.T, by string) {
	t.Helper()
	testutil.MustExec(t, f.db, `UPDATE deposit_balance_readings SET read_at = read_at - ?::interval`, by)
	testutil.MustExec(t, f.db, `UPDATE deposit_balance_read_failures SET failed_at = failed_at - ?::interval`, by)
	testutil.MustExec(t, f.db, `UPDATE chain_effects SET created_at = created_at - ?::interval WHERE blockchain_id = ?`,
		by, f.network)
}

// The chain as a reader sees it: per asset, a balance at a block or across a window.
type chain struct {
	from, to int64
	hash     string
	balances map[uuid.UUID]string
	reads    []uuid.UUID
	// Every asset asked, in order.
	assets    []uuid.UUID
	failFor   map[uuid.UUID]bool
	readCalls int
	// Every read came at background priority, behind the scanner.
	foreground bool
}

func (c *chain) read(ctx context.Context, wallets []Wallet) ([]Reading, error) {
	c.readCalls++
	c.foreground = c.foreground || !httpclient.IsBackground(ctx)
	var readings []Reading
	var failed []string
	for _, wallet := range wallets {
		c.reads = append(c.reads, wallet.DepositWalletID)
		if c.failFor[wallet.DepositWalletID] {
			failed = append(failed, wallet.DepositWalletID.String())
			continue
		}
		for _, asset := range wallet.Assets {
			c.assets = append(c.assets, asset.ID)
			text, ok := c.balances[asset.ID]
			if !ok {
				text = "0"
			}
			balance, err := ledger.ParseExactAmount(text)
			if err != nil {
				return nil, err
			}
			readings = append(readings, Reading{
				DepositWalletID: wallet.DepositWalletID, ChainAssetID: asset.ID, From: c.from, To: c.to,
				BlockHash: c.hash, Balance: balance,
			})
		}
	}
	if len(failed) > 0 {
		return readings, fmt.Errorf("the node refused %s", strings.Join(failed, ", "))
	}
	return readings, nil
}

// At one canonical block of the fixture.
func at(position int64, balances map[uuid.UUID]string) *chain {
	return &chain{from: position, to: position, hash: blockHash(position), balances: balances}
}

// One cycle, as the role the binary connects with.
func (f *fixture) run(t *testing.T, c *chain) error {
	t.Helper()
	return f.runReader(t, c.read)
}

func (f *fixture) runReader(t *testing.T, read Reader) error {
	t.Helper()
	var err error
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		err = Run(context.Background(), runtime, f.network, read)
	})
	return err
}

// Another token on the network in state, which the deposit wallet requested while it was active, or not.
func (f *fixture) addToken(t *testing.T, state string, requested bool) uuid.UUID {
	t.Helper()
	id, coinID := uuid.New(), uuid.New()
	contract := "0x" + strings.ReplaceAll(id.String()+id.String(), "-", "")[:40]
	testutil.MustExec(t, f.db, `INSERT INTO coins (id, code, name, symbol, is_active) VALUES (?, ?, 'Other', 'OTH', true)`,
		coinID, "oth-"+id.String()[:8])
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_assets (
			id, blockchain_id, asset_key, standard, amount_model, decimals, identity, registered_revision, coin_id
		) VALUES (?, ?, ?, 'evm_erc20', 'atomic_integer', 6, jsonb_build_object('contract_address', ?::text), 1, ?)`,
		id, f.network, "evm_erc20:"+contract, contract, coinID)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_asset_states (
			chain_asset_id, blockchain_id, state, allowlist_revision, verified_position, verification, deposit_enabled
		) VALUES (?, ?, 'active', 1, 0, '{"source":"test"}', true)`, id, f.network)
	if requested {
		testutil.MustExec(t, f.db, `
			INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision)
			VALUES (?, ?, ?, 1)`, f.deposit, f.network, id)
	}
	if state != "active" {
		testutil.MustExec(t, f.db, `
			UPDATE chain_asset_states SET state = ?, reason_code = 'recon_test', deposit_enabled = false
			 WHERE chain_asset_id = ?`, state, id)
	}
	return id
}

func (f *fixture) mustRun(t *testing.T, c *chain) {
	t.Helper()
	if err := f.run(t, c); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
}

type incident struct {
	ID       uuid.UUID `gorm:"column:id"`
	Kind     string    `gorm:"column:kind"`
	Status   string    `gorm:"column:status"`
	Position int64     `gorm:"column:position"`
	Chain    string    `gorm:"column:chain_balance"`
	Ledger   string    `gorm:"column:ledger_balance"`
	Delta    string    `gorm:"column:delta"`
}

// Every incident of the wallet's asset, oldest first.
func (f *fixture) incidents(t *testing.T, wallet, asset uuid.UUID) []incident {
	t.Helper()
	var rows []incident
	if err := f.db.Raw(`
		SELECT id, kind, status, position, trim_scale(chain_balance)::text AS chain_balance,
		       trim_scale(ledger_balance)::text AS ledger_balance, trim_scale(delta)::text AS delta
		  FROM deposit_gap_incidents WHERE deposit_wallet_id = ? AND chain_asset_id = ?
		 ORDER BY detected_at, id`, wallet, asset).Scan(&rows).Error; err != nil {
		t.Fatalf("read the incidents: %v", err)
	}
	return rows
}

func (f *fixture) requireNoIncident(t *testing.T, wallet, asset uuid.UUID) {
	t.Helper()
	if rows := f.incidents(t, wallet, asset); len(rows) != 0 {
		t.Fatalf("incidents = %+v, want none", rows)
	}
}

// The one open incident of the wallet's asset.
func (f *fixture) requireOpen(t *testing.T, wallet, asset uuid.UUID, kind string, position int64, chain, counted, delta string) incident {
	t.Helper()
	var open []incident
	for _, row := range f.incidents(t, wallet, asset) {
		if row.Status == "open" {
			open = append(open, row)
		}
	}
	if len(open) != 1 {
		t.Fatalf("open incidents = %+v, want one %s", open, kind)
	}
	got := open[0]
	if got.Kind != kind || got.Position != position || got.Chain != chain || got.Ledger != counted || got.Delta != delta {
		t.Fatalf("open incident = %+v, want %s at %d: chain %s, ledger %s, delta %s",
			got, kind, position, chain, counted, delta)
	}
	return got
}
