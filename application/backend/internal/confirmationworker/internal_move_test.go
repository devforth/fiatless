package confirmationworker

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainhash"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	"github.com/devforth/fiatless/application/backend/internal/depositrecon"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"
	"github.com/devforth/fiatless/application/backend/internal/tronoutbound"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// Bound and recorded in EIP-55, as the treasury binding and a deposit wallet are; effects hold them lowercase.
var evmChecksummedTreasury = treasuryNetwork{
	namespace: "eip155", reference: "11155111", decimals: 18,
	treasury: "0xAb5801a7D398351b8bE11C439e05C5B3259aeC9B", ours: "0xfB6916095ca1df60bB79Ce92cE3Ea74c37c5d359",
	foreign: "0xdbF03B407c01E7cD3CBea99509d93f8DDDC8C6FB",
}

// A network whose treasury is bound and whose other address is an active deposit wallet: the sweeps and gas top-ups
// below are written as their lanes write them, and their transactions as the scanner records them.
type moveFixture struct {
	*treasuryFixture
	protocol  string
	depositID uuid.UUID
	hashes    int
}

func seedMoveNetwork(t *testing.T, network treasuryNetwork, protocol string) *moveFixture {
	t.Helper()
	f := seedTreasuryNetwork(t, network)
	f.depositAddress(t)
	m := &moveFixture{treasuryFixture: f, protocol: protocol}
	if err := f.db.Raw(`SELECT id FROM deposit_wallets WHERE wallet_id = ?`, f.oursWalletID).
		Row().Scan(&m.depositID); err != nil {
		t.Fatal(err)
	}
	mustExec(t, f.db, `UPDATE chain_assets SET withdraw_enabled = true WHERE id = ?`, f.assetID)
	m.swept(t, f.assetID)
	return m
}

// The asset's policy row, enabled: what admits its sweeps.
func (m *moveFixture) swept(t *testing.T, asset uuid.UUID) {
	t.Helper()
	mustExec(t, m.db, `
		INSERT INTO chain_sweep_policies (chain_asset_id, blockchain_id, minimum_sweep_amount, changed_by, change_reason)
		VALUES (?, ?, 1, 'move-test', 'test')`, asset, m.blockchainID)
}

// An address as effects store it.
func (m *moveFixture) at(address string) string {
	if m.network.namespace == "eip155" {
		return strings.ToLower(address)
	}
	return address
}

func (m *moveFixture) nextHash() string {
	m.hashes++
	return spelled(m.protocol, fmt.Sprintf("5e%062x", m.hashes))
}

// The transaction hash digits name, in its family's spelling; Solana's is a 64-byte signature.
func spelled(protocol, digits string) string {
	if protocol == "solana" {
		digits += digits
	}
	hash, err := chainhash.Transaction(chainhash.Protocol(protocol), digits)
	if err != nil {
		panic(err)
	}
	return hash
}

// What the schema stores beside the protocol's signed intents, for a fixture that signs nothing: the columns and their
// values, each led by a comma.
func intentTerms(protocol string) (columns, values string) {
	switch protocol {
	case "tron":
		return ", tron_expiration", ", now()"
	case "xrpl":
		return ", xrpl_account_sequence, xrpl_last_ledger_sequence, xrpl_source_address",
			", 1, 1, 'rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh'"
	case "solana":
		return ", solana_last_valid_block_height, solana_signed_at_block_height, solana_rent_lamports", ", 2, 1, 0"
	}
	return "", ""
}

// A token of the network the deposit address requests, active and sweepable.
func (m *moveFixture) token(t *testing.T) uuid.UUID {
	t.Helper()
	standard, contract := "tron_trc20", "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
	if m.protocol == "evm" {
		standard, contract = "evm_erc20", "0x1c7d4b196cb0c7b01d743fbc6116a902379c7238"
	}
	id := uuid.New()
	mustExec(t, m.db, `
		INSERT INTO chain_assets (
			id, blockchain_id, coin_id, asset_key, standard, amount_model, decimals, identity, registered_revision,
			state, deposit_enabled, withdraw_enabled, verified_position
		) VALUES (?, ?, ?, ?, ?, 'atomic_integer', 6, jsonb_build_object('contract_address', ?::text), 1,
		          'active', true, true, 0)`,
		id, m.blockchainID, m.coinID, "token:"+contract, standard, contract)
	m.swept(t, id)
	return id
}

// A queued sweep of the deposit address's asset to the treasury, waiting on after when it names a gas top-up.
func (m *moveFixture) sweep(t *testing.T, tx *gorm.DB, asset uuid.UUID, amount string, after *uuid.UUID) uuid.UUID {
	t.Helper()
	id := uuid.New()
	mustExec(t, tx, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, kind, source_wallet_id, source_address,
			max_fee_atomic, after_withdrawal_id, amount, destination_type, destination_address, fee_policy,
			status, next_attempt_at, requested_by
		) VALUES (?, ?, ?, 'sweep', ?, ?, 1000000, ?, ?::numeric, 'address', ?, 'normal', 'queued', now(),
			'internal-move-test')`,
		id, m.blockchainID, asset, m.depositID, m.network.ours, after, amount, m.network.treasury)
	return id
}

// A gas top-up of the treasury's native asset to the deposit address, and the token sweep that waits on it.
func (m *moveFixture) topUp(t *testing.T, token uuid.UUID, gas, tokens string) (topUp, sweep uuid.UUID) {
	t.Helper()
	topUp = uuid.New()
	if err := m.db.Transaction(func(tx *gorm.DB) error {
		mustExec(t, tx, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, kind, amount, destination_type,
				destination_address, fee_policy, status, next_attempt_at, requested_by
			) VALUES (?, ?, ?, 'gas_top_up', ?::numeric, 'address', ?, 'normal', 'queued', now(),
				'internal-move-test')`,
			topUp, m.blockchainID, m.assetID, gas, m.network.ours)
		sweep = m.sweep(t, tx, token, tokens, &topUp)
		return nil
	}); err != nil {
		t.Fatalf("plan the gas top-up and its sweep: %v", err)
	}
	return topUp, sweep
}

// Its lane claims and signs it, recording the hash before any send; from is the signing address.
func (m *moveFixture) sign(t *testing.T, withdrawalID uuid.UUID, from string) (hash string, fence int64) {
	t.Helper()
	hash = m.nextHash()
	if err := m.db.Raw(`
		UPDATE withdrawals
		   SET status = 'signing', next_attempt_at = NULL, lease_owner = 'lane',
		       lease_acquired_at = clock_timestamp(), lease_expires_at = clock_timestamp() + interval '1 minute',
		       lease_fencing_token = lease_fencing_token + 1, attempt_count = attempt_count + 1,
		       last_attempt_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = ?
		RETURNING lease_fencing_token`, withdrawalID).Row().Scan(&fence); err != nil {
		t.Fatalf("claim the move: %v", err)
	}
	var allocation *uuid.UUID
	identity := "{}"
	if m.protocol == "evm" {
		address, id := strings.ToLower(from), uuid.New()
		mustExec(t, m.db, `
			INSERT INTO evm_account_nonce_states (id, blockchain_id, address, next_nonce)
			VALUES (?, ?, ?, 0)`, uuid.New(), m.blockchainID, address)
		mustExec(t, m.db, `
			INSERT INTO evm_nonce_allocations (
				id, nonce_state_id, blockchain_id, address, withdrawal_id, nonce, allocation_fencing_token,
				withdrawal_fencing_token, allocated_by)
			SELECT ?, state.id, state.blockchain_id, state.address, ?, 0, 1, ?, 'lane'
			  FROM evm_account_nonce_states AS state WHERE state.blockchain_id = ? AND state.address = ?`,
			id, withdrawalID, fence, m.blockchainID, address)
		allocation, identity = &id, fmt.Sprintf(`{"nonce": "0", "from_address": %q}`, address)
	}
	columns, values := intentTerms(m.protocol)
	mustExec(t, m.db, `
		INSERT INTO signed_transaction_intents (
			id, withdrawal_id, blockchain_id, chain_asset_id, signing_generation, withdrawal_fencing_token, protocol,
			protocol_identity, evm_nonce_allocation_id, tx_hash, signed_transaction_bytes, signed_transaction_sha256,
			signer_key_reference, signed_by, signed_at`+columns+`
		) SELECT ?, withdrawal.id, withdrawal.blockchain_id, withdrawal.chain_asset_id, 1, ?, ?, ?::jsonb, ?, ?,
		         convert_to(?, 'UTF8'), sha256(convert_to(?, 'UTF8')), 'fixture', 'lane', clock_timestamp()`+values+`
		    FROM withdrawals AS withdrawal WHERE withdrawal.id = ?`,
		uuid.New(), fence, m.protocol, identity, allocation, hash, hash, hash, withdrawalID)
	return hash, fence
}

// Raw amounts in atomic units, as decoders write them: a payout's or a move's transfer is read by them.
func (m *moveFixture) atomic(t *testing.T, transactionID uuid.UUID) {
	t.Helper()
	testutil.WithTriggersDisabled(t, m.db, "chain_effects", func(tx *gorm.DB) {
		mustExec(t, tx, `
			UPDATE chain_effects AS effect
			   SET raw_amount = trim_scale(effect.amount * power(10::numeric, asset.decimals))::text
			  FROM chain_events AS event, chain_assets AS asset
			 WHERE event.id = effect.event_id AND event.chain_transaction_id = ? AND asset.id = effect.chain_asset_id`,
			transactionID)
	})
}

func (m *moveFixture) broadcast(t *testing.T, withdrawalID uuid.UUID, hash string) {
	t.Helper()
	mustExec(t, m.db, `
		UPDATE withdrawals
		   SET status = 'broadcast', tx_hash = ?, broadcast_at = clock_timestamp(),
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL, updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'signing'`, hash, withdrawalID)
}

// The scanner records the transaction, still to confirm; an effect that names a wallet makes it visible at ingest.
func (m *moveFixture) land(t *testing.T, position int64, hash string, effects ...treasuryEffect) uuid.UUID {
	t.Helper()
	return m.landing(t, treasuryTransaction{position: position, hash: hash, effects: effects})
}

func (m *moveFixture) landing(t *testing.T, spec treasuryTransaction) uuid.UUID {
	t.Helper()
	spec.pending = true
	transactionID, _ := m.record(t, spec)
	m.atomic(t, transactionID)
	m.visibleAtIngest(t, transactionID, spec.effects)
	return transactionID
}

func (m *moveFixture) visibleAtIngest(t *testing.T, transactionID uuid.UUID, effects []treasuryEffect) {
	t.Helper()
	if slices.ContainsFunc(effects, func(effect treasuryEffect) bool { return effect.wallet != nil }) {
		mustExec(t, m.db, `
			INSERT INTO ledger_chain_transaction_roles (chain_transaction_id, blockchain_id, role)
			VALUES (?, ?, 'deposit') ON CONFLICT DO NOTHING`, transactionID, m.blockchainID)
	}
}

// The confirmation lane's run, as its own role, to the end of the late work.
func (m *moveFixture) confirm(t *testing.T) {
	t.Helper()
	result, err := drainAsRuntime(t, m.db, m.blockchainID, m.stream)
	if err != nil || result.Disposition != DrainCaughtUp {
		t.Fatalf("drain = %+v, %v; want caught up", result, err)
	}
}

func (m *moveFixture) roles(t *testing.T, transactionID uuid.UUID) []string {
	t.Helper()
	var roles []string
	if err := m.db.Raw(`SELECT role FROM ledger_chain_transaction_roles WHERE chain_transaction_id = ? ORDER BY role`,
		transactionID).Scan(&roles).Error; err != nil {
		t.Fatal(err)
	}
	return roles
}

func (m *moveFixture) status(t *testing.T, withdrawalID uuid.UUID) (status string, linked *uuid.UUID) {
	t.Helper()
	if err := m.db.Raw(`SELECT status, chain_transaction_id FROM withdrawals WHERE id = ?`, withdrawalID).
		Row().Scan(&status, &linked); err != nil {
		t.Fatal(err)
	}
	return status, linked
}

func (m *moveFixture) count(t *testing.T, query string, args ...any) int64 {
	t.Helper()
	var count int64
	if err := m.db.Raw(query, args...).Row().Scan(&count); err != nil {
		t.Fatalf("count %.60q: %v", query, err)
	}
	return count
}

func (m *moveFixture) postings(t *testing.T) int64 {
	return m.count(t, `SELECT count(*) FROM ledger_postings WHERE blockchain_id = ?`, m.blockchainID)
}

func requireAmount(t *testing.T, what string, got decimal.Decimal, want string) {
	t.Helper()
	if !got.Equal(decimal.RequireFromString(want)) {
		t.Fatalf("%s = %s, want %s", what, got, want)
	}
}

// What a merchant reads of the transaction: getTransaction's amounts, and no transaction.* event, since a move between
// the install's own addresses pays no customer.
func (m *moveFixture) requireMerchantAmounts(t *testing.T, transactionID uuid.UUID, want map[uuid.UUID]string) {
	t.Helper()
	if told := m.count(t, `SELECT count(*) FROM outbox_events WHERE aggregate_type = 'chain_transaction'
		AND aggregate_id = ?`, transactionID.String()); told != 0 {
		t.Fatalf("the move sent %d transaction.* events, want none", told)
	}
	store, err := repositories.NewSQLExternalAPIStore(m.db, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	record, err := store.GetTransaction(t.Context(), transactionID)
	if err != nil {
		t.Fatalf("getTransaction: %v", err)
	}
	got := map[uuid.UUID]string{}
	for _, amount := range record.Amounts {
		got[amount.ChainAssetID] = amount.Amount.String()
	}
	if len(got) != len(want) {
		t.Fatalf("getTransaction amounts = %v, want %v", got, want)
	}
	for asset, amount := range want {
		if !decimal.RequireFromString(got[asset]).Equal(decimal.RequireFromString(amount)) {
			t.Fatalf("getTransaction amounts = %v, want %v", got, want)
		}
	}
}

// Test 1: the deposit's debit and the treasury's credit each post once from effects and cancel, so a native sweep moves
// the ledger by its fee alone, with no settlement posting, on every account family and in each one's address spelling.
func TestANativeSweepMovesTheLedgerByItsFeeAlone(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		network  treasuryNetwork
		protocol string
	}{
		{tronTreasury, "tron"}, {xrplTreasury, "xrpl"}, {solanaTreasury, "solana"}, {evmChecksummedTreasury, "evm"},
	} {
		t.Run(test.protocol, func(t *testing.T) {
			t.Parallel()
			m := seedMoveNetwork(t, test.network, test.protocol)
			ours, treasury := m.at(m.network.ours), m.at(m.network.treasury)
			m.land(t, 30, m.nextHash(), treasuryEffect{address: m.at(m.network.foreign), amount: "-10"},
				treasuryEffect{address: ours, amount: "10", wallet: &m.oursWalletID})
			m.confirm(t)
			requireAmount(t, "the deposit's credit", m.balance(t, m.assetID), "10")

			sweep := m.sweep(t, m.db, m.assetID, "9.99", nil)
			hash, _ := m.sign(t, sweep, m.network.ours)
			m.broadcast(t, sweep, hash)
			landed := m.land(t, 40, hash,
				treasuryEffect{address: ours, amount: "-9.99", wallet: &m.oursWalletID},
				treasuryEffect{address: ours, amount: "-0.01", fee: true, wallet: &m.oursWalletID},
				treasuryEffect{address: treasury, amount: "9.99"})
			m.confirm(t)

			requireAmount(t, "the native balance after the sweep", m.balance(t, m.assetID), "9.99")
			if got, want := m.posted(t, landed), []string{
				ours + " debit 9.99", ours + " debit 0.01", treasury + " credit 9.99",
			}; !slices.Equal(got, want) {
				t.Fatalf("the sweep's postings = %q, want each leg and the fee once: %q", got, want)
			}
			if settled := m.count(t, `SELECT count(*) FROM ledger_postings WHERE source_type = 'withdrawal_settlement'`); settled != 0 {
				t.Fatalf("%d settlement postings, want none: an internal move posts from its effects", settled)
			}
			if status, linked := m.status(t, sweep); status != "confirming" || linked == nil || *linked != landed {
				t.Fatalf("the sweep is %s linked to %v, want confirming on its transaction %s", status, linked, landed)
			}
			if roles := m.roles(t, landed); !slices.Equal(roles, []string{"deposit", "sweep"}) {
				t.Fatalf("the sweep's transaction has roles %v, want deposit and sweep, never withdrawal", roles)
			}
			m.requireMerchantAmounts(t, landed, map[uuid.UUID]string{m.assetID: "0"})

			before := m.postings(t)
			m.requireIdle(t)
			m.confirm(t)
			if after := m.postings(t); after != before {
				t.Fatalf("the late work posted %d more, want none", after-before)
			}

			// Nothing leaves an internal move's landing waiting for a settlement posting, so a Count settles.
			m.readTreasury(t, m.assetID, 60, "109.99")
			count, err := m.countTreasury(t, m.assetID, 60, "100")
			if err != nil {
				t.Fatalf("a Count after the sweep: %v", err)
			}
			if adjusted := m.adjustments(t, m.assetID); count.Gap != "100" ||
				!slices.Equal(adjusted, []string{"credit 100 at 60"}) {
				t.Fatalf("the Count credited a gap of %s (%q), want the treasury's 100 of outside funding alone",
					count.Gap, adjusted)
			}
		})
	}
}

// A gas top-up to a deposit address, then its token's sweep: both legs of the top-up and the sweep's fee post, the token
// moves nothing on the ledger, and native falls by the two fees.
func TestAGasTopUpAndItsTokenSweepMoveTheLedgerByTheirFees(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		network  treasuryNetwork
		protocol string
	}{{tronTreasury, "tron"}, {evmChecksummedTreasury, "evm"}} {
		t.Run(test.protocol, func(t *testing.T) {
			t.Parallel()
			m := seedMoveNetwork(t, test.network, test.protocol)
			ours, treasury, token := m.at(m.network.ours), m.at(m.network.treasury), m.token(t)
			// The treasury's own funding from outside: no gate is open, so the ledger counts none of it.
			m.record(t, treasuryTransaction{position: 20, effects: []treasuryEffect{
				{address: m.at(m.network.foreign), amount: "-10"}, {address: treasury, amount: "10"},
			}})
			m.land(t, 30, m.nextHash(), treasuryEffect{address: m.at(m.network.foreign), amount: "-5", asset: token},
				treasuryEffect{address: ours, amount: "5", asset: token, wallet: &m.oursWalletID})
			m.confirm(t)

			topUp, sweep := m.topUp(t, token, "1.1", "5")
			hash, _ := m.sign(t, topUp, m.network.treasury)
			m.broadcast(t, topUp, hash)
			gas := m.land(t, 40, hash,
				treasuryEffect{address: treasury, amount: "-1.1"},
				treasuryEffect{address: treasury, amount: "-0.27", fee: true},
				treasuryEffect{address: ours, amount: "1.1"})
			m.confirm(t)
			if got, want := m.posted(t, gas), []string{
				treasury + " debit 1.1", treasury + " debit 0.27", ours + " credit 1.1",
			}; !slices.Equal(got, want) {
				t.Fatalf("the top-up's postings = %q, want %q", got, want)
			}
			if roles := m.roles(t, gas); !slices.Equal(roles, []string{"deposit", "sweep"}) {
				t.Fatalf("the top-up's transaction has roles %v, want deposit and sweep", roles)
			}

			hash, _ = m.sign(t, sweep, m.network.ours)
			m.broadcast(t, sweep, hash)
			swept := m.land(t, 50, hash,
				treasuryEffect{address: ours, amount: "-5", asset: token, wallet: &m.oursWalletID},
				treasuryEffect{address: treasury, amount: "5", asset: token},
				treasuryEffect{address: ours, amount: "-0.5", fee: true})
			m.confirm(t)
			if got, want := m.posted(t, swept), []string{
				ours + " debit 5", treasury + " credit 5", ours + " debit 0.5",
			}; !slices.Equal(got, want) {
				t.Fatalf("the token sweep's postings = %q, want %q", got, want)
			}
			requireAmount(t, "the token balance", m.balance(t, token), "5")
			requireAmount(t, "the native balance", m.balance(t, m.assetID), "-0.77")
			m.requireMerchantAmounts(t, gas, map[uuid.UUID]string{m.assetID: "0"})
			m.requireMerchantAmounts(t, swept, map[uuid.UUID]string{token: "0"})
			for _, move := range []uuid.UUID{topUp, sweep} {
				if status, _ := m.status(t, move); status != "confirming" {
					t.Fatalf("move %s is %s, want confirming", move, status)
				}
			}

			// The treasury's funding is the gap a Count credits, and nothing of the two moves holds it.
			m.readTreasury(t, m.assetID, 60, "8.63")
			if _, err := m.countTreasury(t, m.assetID, 60, "10"); err != nil {
				t.Fatalf("a Count after the top-up and its sweep: %v", err)
			}
		})
	}
}

// The scanner confirms a gas top-up whose lane crashed before it recorded the send. Its intent
// predates the broadcast, so both legs and the fee post, and the move stays its lane's to adopt.
func TestATopUpConfirmedWhileItsLaneStillSignsPostsBothLegs(t *testing.T) {
	t.Parallel()
	m := seedMoveNetwork(t, tronTreasury, "tron")
	ours, treasury, token := m.network.ours, m.network.treasury, m.token(t)
	topUp, _ := m.topUp(t, token, "1.1", "5")
	hash, _ := m.sign(t, topUp, treasury)
	landed := m.land(t, 40, hash,
		treasuryEffect{address: treasury, amount: "-1.1"},
		treasuryEffect{address: treasury, amount: "-0.27", fee: true},
		treasuryEffect{address: ours, amount: "1.1"})
	m.confirm(t)

	if got, want := m.posted(t, landed), []string{
		treasury + " debit 1.1", treasury + " debit 0.27", ours + " credit 1.1",
	}; !slices.Equal(got, want) {
		t.Fatalf("the top-up's postings = %q, want %q", got, want)
	}
	if status, linked := m.status(t, topUp); status != "signing" || linked != nil {
		t.Fatalf("the top-up is %s linked to %v, want it left signing for its lane", status, linked)
	}
	requireAmount(t, "the native balance", m.balance(t, m.assetID), "-0.27")
	// Sent again under a newer hash, it is not this older one's when a reorg lands that again.
	m.broadcast(t, topUp, m.nextHash())
	m.revert(t, landed, 40)
	m.reinclude(t, landed, 45)
	m.atomic(t, landed)
	m.confirm(t)
	if status, linked := m.status(t, topUp); status != "broadcast" || linked != nil {
		t.Fatalf("the top-up sent under a newer hash is %s linked to %v, want it still broadcast", status, linked)
	}
}

// A top-up's transaction confirmed before any 'sweep' role named it (its intent written after, as a restore's
// recovery can): no other list or check holds its treasury leg, so a Count then would book the leg's absence as a gap
// and the leg once more when it posts. The Count waits on the landing until the role, then counts the real gap.
func TestACountWaitsForAnInternalMovesRole(t *testing.T) {
	t.Parallel()
	m := seedMoveNetwork(t, tronTreasury, "tron")
	ours, treasury, token := m.network.ours, m.network.treasury, m.token(t)
	m.record(t, treasuryTransaction{position: 20, effects: []treasuryEffect{
		{address: m.network.foreign, amount: "-100"}, {address: treasury, amount: "100"},
	}})
	topUp, _ := m.topUp(t, token, "1.1", "5")
	hash, _ := m.sign(t, topUp, treasury)
	m.broadcast(t, topUp, hash)
	// Unnamed at the deposit address, whose own role would post both legs.
	mustExec(t, m.db, `ALTER TABLE chain_effects DISABLE TRIGGER chain_effects_name_requested_wallet`)
	landed, _ := m.record(t, treasuryTransaction{position: 40, hash: hash, effects: []treasuryEffect{
		{address: treasury, amount: "-1.1"}, {address: treasury, amount: "-0.27", fee: true},
		{address: ours, amount: "1.1"},
	}})
	mustExec(t, m.db, `ALTER TABLE chain_effects ENABLE TRIGGER chain_effects_name_requested_wallet`)
	m.atomic(t, landed)
	m.requireIdle(t)
	m.readTreasury(t, m.assetID, 60, "98.63")

	_, err := m.countTreasury(t, m.assetID, 60, "100")
	requireCountRefusal(t, err, ops.CountNotSettled, treasurycustody.ReasonSweepUnlinked)
	if posted := m.posted(t, landed); len(posted) != 0 {
		t.Fatalf("premise: the top-up's legs posted %q before any role named them", posted)
	}

	// Its lane links the role as it settles.
	mustExec(t, m.db, `
		INSERT INTO ledger_chain_transaction_roles (chain_transaction_id, blockchain_id, role) VALUES (?, ?, 'sweep')`,
		landed, m.blockchainID)
	var counted bool
	if err := m.db.Raw(`
		SELECT `+depositrecon.LedgerCounts+` FROM (
		    SELECT effect.id, effect.wallet_id, effect.address, event.chain_transaction_id, effect.blockchain_id
		      FROM chain_effects AS effect JOIN chain_events AS event ON event.id = effect.event_id
		     WHERE event.chain_transaction_id = ? AND effect.address = ?) AS movement`, landed, ours).
		Row().Scan(&counted); err != nil || !counted {
		t.Fatalf("the deposit reconciliation counts the top-up's credit at the deposit address: %t (%v), want true "+
			"once the role makes it the ledger's", counted, err)
	}
	m.confirm(t)
	if got, want := m.posted(t, landed), []string{
		treasury + " debit 1.1", treasury + " debit 0.27", ours + " credit 1.1",
	}; !slices.Equal(got, want) {
		t.Fatalf("the top-up's postings = %q, want %q", got, want)
	}
	count, err := m.countTreasury(t, m.assetID, 60, "100")
	if err != nil {
		t.Fatalf("a Count once the role named the top-up: %v", err)
	}
	if adjusted := m.adjustments(t, m.assetID); count.Gap != "100" ||
		!slices.Equal(adjusted, []string{"credit 100 at 60"}) {
		t.Fatalf("the Count credited a gap of %s (%q), want the treasury's 100 of outside funding alone",
			count.Gap, adjusted)
	}
}

// The deposit's native sweep of 9.99 TRX in the block at position, through the real Tron decoder and the scanner's writer.
func (m *moveFixture) sweepAt(t *testing.T, position int64, hash string) uuid.UUID {
	t.Helper()
	decoder, err := chaintron.NewDecoder(chaintron.Asset{ChainAssetID: m.assetID, Decimals: 6}, nil)
	if err != nil {
		t.Fatal(err)
	}
	blockID, blockHash, treasury := uuid.New(), fmt.Sprintf("%064x", position), m.network.treasury
	mustExec(t, m.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
		VALUES (?, ?, ?, ?, ?, now(), 'canonical')`,
		blockID, m.blockchainID, position, blockHash, fmt.Sprintf("%064x", position-1))
	m.blocks[position] = blockID
	decoded, err := decoder.Decode(chaintron.Observation{
		TxHash: hash, BlockHash: blockHash, BlockNumber: uint64(position), //nolint:gosec // G115: a small constant
		ContractType: chaintron.ContractTypeTransfer, From: m.network.ours, To: &treasury,
		ValueSun: "9990000", FeeSun: "10000", Succeeded: true,
	})
	if err != nil {
		t.Fatalf("decode the sweep: %v", err)
	}
	eventTime := time.Now().UTC().Truncate(time.Microsecond)
	transaction, err := scan.CanonicalTransaction(decoded, &blockID, &eventTime)
	if err != nil {
		t.Fatal(err)
	}
	return writeAsScanner(t, m.db, m.blockchainID, transaction)
}

// A sweep in a block the reading covers but the policy does not confirm yet, its lane having linked it:
// the treasury holds it and the ledger does not, so no Count books it as new. Its own confirmation does.
func TestACountWaitsForAnOrdinarySweepToConfirm(t *testing.T) {
	t.Parallel()
	m := seedMoveNetwork(t, tronTreasury, "tron")
	m.land(t, 30, m.nextHash(), treasuryEffect{address: m.network.foreign, amount: "-10"},
		treasuryEffect{address: m.network.ours, amount: "10", wallet: &m.oursWalletID})
	m.confirm(t)
	m.requireConfirmations(t, 20)
	scannedTo := func(position int64) {
		m.block(t, position)
		testutil.MoveCheckpoint(t, m.db, m.blockchainID, m.stream, position)
		m.confirm(t)
	}
	sweep := m.sweep(t, m.db, m.assetID, "9.99", nil)
	hash, _ := m.sign(t, sweep, m.network.ours)
	m.broadcast(t, sweep, hash)
	landed := m.sweepAt(t, 110, hash)
	scannedTo(122)
	store, err := tronoutbound.NewStore(m.db)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SettleNext(t.Context(), "tron-settler"); !errors.Is(err, outbound.ErrNothingToSettle) {
		t.Fatalf("the sweep's lane before the confirmation: %v, want it linked and nothing settled", err)
	}
	if status, linked := m.status(t, sweep); status != "confirming" || linked == nil || *linked != landed {
		t.Fatalf("premise: the sweep is %s linked to %v, want it confirming in its landing", status, linked)
	}
	m.readTreasury(t, m.assetID, 115, "9.99")
	_, err = m.countTreasury(t, m.assetID, 115, "9.99")
	requireCountRefusal(t, err, ops.CountNotSettled, treasurycustody.ReasonMovementUnconfirmed)

	scannedTo(140)
	requireAmount(t, "the native balance once the sweep confirmed", m.balance(t, m.assetID), "9.99")
	_, err = m.countTreasury(t, m.assetID, 115, "9.99")
	requireCountRefusal(t, err, ops.CountNothingToCount, "")
}

// A gas top-up to a deposit address lands as that address's credit, but the treasury, a
// wallet of ours, sent it: no confirmation names the address as paid, as a stranger's same payment beside it does.
func TestAGasTopUpToANativeDepositAnnouncesNoCustomerPayment(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		network  treasuryNetwork
		protocol string
	}{{tronTreasury, "tron"}, {evmChecksummedTreasury, "evm"}} {
		t.Run(test.protocol, func(t *testing.T) {
			t.Parallel()
			m := seedMoveNetwork(t, test.network, test.protocol)
			ours, treasury, token := m.at(m.network.ours), m.at(m.network.treasury), m.token(t)
			paid := m.land(t, 30, m.nextHash(), treasuryEffect{address: m.at(m.network.foreign), amount: "-1.1"},
				treasuryEffect{address: ours, amount: "1.1", wallet: &m.oursWalletID})
			topUp, _ := m.topUp(t, token, "1.1", "5")
			hash, _ := m.sign(t, topUp, m.network.treasury)
			m.broadcast(t, topUp, hash)
			gas := m.land(t, 40, hash,
				treasuryEffect{address: treasury, amount: "-1.1"},
				treasuryEffect{address: treasury, amount: "-0.27", fee: true},
				treasuryEffect{address: ours, amount: "1.1", wallet: &m.oursWalletID})
			m.confirm(t)
			// What a transaction.* event says was paid, whether or not the move's own state holds it back yet, and
			// what was announced so far.
			named := func(transaction uuid.UUID) string {
				credits, err := paymentStatement(m.db, transaction, "event.chain_transaction_id = ?"+settledEvents,
					false)
				if err != nil {
					t.Fatal(err)
				}
				stated, err := json.Marshal(credits)
				if err != nil {
					t.Fatal(err)
				}
				var announced []string
				if err := m.db.Raw(`SELECT (payload->'credits')::text FROM outbox_events
					WHERE aggregate_type = 'chain_transaction' AND aggregate_id = ?`, transaction.String()).
					Scan(&announced).Error; err != nil {
					t.Fatal(err)
				}
				return string(stated) + " " + strings.Join(announced, " ")
			}
			if wallets := named(paid); strings.Count(wallets, m.depositID.String()) != 2 {
				t.Fatalf("premise: a stranger's payment states and announces %s, want the deposit as paid", wallets)
			}
			if wallets := named(gas); strings.Contains(wallets, m.depositID.String()) {
				t.Fatalf("the top-up states or announces %s, want no customer paid by the treasury", wallets)
			}
			if got, want := m.posted(t, gas), []string{
				treasury + " debit 1.1", treasury + " debit 0.27", ours + " credit 1.1",
			}; !slices.Equal(got, want) {
				t.Fatalf("the top-up's postings = %q, want %q", got, want)
			}
		})
	}
}

// A failed internal move whose own bytes landed after all posts its legs from effects and names no incident: the
// failed_payout_landed incident is a payout's, whose settlement gave its holds back.
func TestAFailedInternalMoveThatLandsNamesNoIncident(t *testing.T) {
	t.Parallel()
	m := seedMoveNetwork(t, tronTreasury, "tron")
	ours, treasury, token := m.network.ours, m.network.treasury, m.token(t)
	topUp, _ := m.topUp(t, token, "1.1", "5")
	hash, fence := m.sign(t, topUp, treasury)
	if err := m.db.Transaction(func(tx *gorm.DB) error {
		return outbound.FailExhausted(tx, topUp, fence, "lane")
	}); err != nil {
		t.Fatalf("fail the top-up: %v", err)
	}
	landed := m.land(t, 40, hash,
		treasuryEffect{address: treasury, amount: "-1.1"},
		treasuryEffect{address: treasury, amount: "-0.27", fee: true},
		treasuryEffect{address: ours, amount: "1.1"})
	m.confirm(t)

	if incidents := m.incidents(t); len(incidents) != 0 {
		t.Fatalf("incidents = %+v, want none for an internal move", incidents)
	}
	if got, want := m.posted(t, landed), []string{
		treasury + " debit 1.1", treasury + " debit 0.27", ours + " credit 1.1",
	}; !slices.Equal(got, want) {
		t.Fatalf("the landed top-up's postings = %q, want %q", got, want)
	}
}

// The console reads the gap outflow view, whose uncounted spend now spells an internal move's addresses by the
// function effects are spelled by.
func TestTheConsoleReadsTheGapOutflowView(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	testutil.WithPostgresRole(t, db, testutil.PostgresAdminRole, func(console *gorm.DB) {
		var rows int64
		if err := console.Raw(`SELECT count(*) FROM public.deposit_gap_outflows`).Row().Scan(&rows); err != nil {
			t.Fatalf("the console reads the outflow view: %v", err)
		}
	})
}
