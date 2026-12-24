package xrploutbound

// The XRPL payout lane carries sweeps: a deposit wallet's own key signs each from its own account, sequence and lock,
// it holds only its fee, and what the treasury refuses or the deposit no longer holds never spends an attempt or a fee.

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	fiatlessxrplwallet "github.com/devforth/fiatless/application/backend/internal/blockchains/xrpl/wallet"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"
	keywallet "github.com/devforth/fiatless/application/backend/internal/wallet"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// The planner's sweep of a 25 XRP deposit under a 1 XRP reserve: everything above it but the 20-drop fee.
const (
	sweepAmount   = "23.99998"
	sweepFeeDrops = 20
)

// rippled as a sweep meets it: accounts by address (an absent one answers actNotFound), the reserve, and the sends.
type sweepNode struct {
	accounts map[string]AccountState
	unread   map[string]error
	reserve  NetworkReserve
	outcome  SendOutcome
	asked    []string
	sent     []string
}

func (n *sweepNode) AccountState(_ context.Context, address string) (AccountState, error) {
	n.asked = append(n.asked, address)
	if err := n.unread[address]; err != nil {
		return AccountState{}, err
	}
	account, ok := n.accounts[address]
	if !ok {
		return AccountState{}, fmt.Errorf("%w: actNotFound", ErrAccountNotFound)
	}
	return account, nil
}

func (n *sweepNode) NetworkReserve(context.Context) (NetworkReserve, error) { return n.reserve, nil }

func (n *sweepNode) Simulate(context.Context, map[string]any) (string, error) {
	return "", errors.New("a sweep is not dry-run")
}

func (n *sweepNode) Submit(_ context.Context, blob string) (SendOutcome, string, error) {
	n.sent = append(n.sent, blob)
	raw, err := hex.DecodeString(blob)
	if err != nil {
		return SendRejected, "", err
	}
	hash, err := HashSignedBlob(raw)
	if n.outcome != "" && n.outcome != SendAccepted {
		return n.outcome, "", errors.New("connection reset")
	}
	return SendAccepted, hash, err
}

// One seed's deposit wallet (index 7), XRP swept by policy, its account funded with 25 XRP at sequence 5; the treasury
// funded at sequence 40.
type sweepFixture struct {
	*fixture
	generator *keywallet.BIPKeyGenerator
	keys      *DepositKeys
	meta      uuid.UUID
	deposit   outbound.DepositKey
	node      *sweepNode
}

func newSweepFixture(t *testing.T) *sweepFixture {
	t.Helper()
	return sweepFixtureOn(t, newFixture(t))
}

func sweepFixtureOn(t *testing.T, base *fixture) *sweepFixture {
	t.Helper()
	generator := keywallet.NewBIP44KeyGenerator(depositKeysTestMnemonic, "")
	keys, err := NewDepositKeys(generator)
	if err != nil {
		t.Fatal(err)
	}
	s := &sweepFixture{fixture: base, generator: generator, keys: keys, meta: uuid.New()}
	s.node = &sweepNode{
		accounts: map[string]AccountState{
			treasuryAddress: {Sequence: 40, ValidatedLedger: 1000, BalanceDrops: 50_000_000},
		},
		unread:  map[string]error{},
		reserve: NetworkReserve{BaseDrops: 1_000_000, IncrementDrops: 200_000},
	}
	mustExec(t, s.db, `
		INSERT INTO chain_sweep_policies (chain_asset_id, blockchain_id, minimum_sweep_amount, retain_amount,
		       changed_by, change_reason)
		VALUES (?, ?, 0.000001, 0, 'xrpl-test', 'test')`, s.assetID, s.blockchainID)
	testutil.SeedCustodyRoot(t, s.db, s.meta, s.blockchainID, treasuryAddress)
	s.deposit = s.depositAt(t, 7)
	return s
}

// An active deposit wallet at the seed's index, as the wallet manager records it; its account holds 25 XRP at sequence 5.
func (s *sweepFixture) depositAt(t *testing.T, index uint32) outbound.DepositKey {
	t.Helper()
	bip32Key, err := s.generator.CreateBIP32Key(144, 0, 0, index)
	if err != nil {
		t.Fatal(err)
	}
	key := outbound.DepositKey{
		WalletID: uuid.New(), DerivationPath: s.generator.GetDerivationPath(144, 0, 0, index),
		Address: fiatlessxrplwallet.NewXRPLWallet(bip32Key).GetAddress().String(),
	}
	mustExec(t, s.db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, now(), now())`, key.WalletID, key.Address, s.meta, index, key.DerivationPath)
	mustExec(t, s.db, `
		INSERT INTO deposit_wallets (id, blockchain_id, wallet_id, external_id,
		       actual_address_type, address, status, history_sync_status, requested_by)
		VALUES (?, ?, ?, ?, 'seeded', ?, 'active', 'pending', 'xrpl-test')`,
		key.WalletID, s.blockchainID, key.WalletID, fmt.Sprintf("sweep-test-%d", index), key.Address)
	s.node.accounts[key.Address] = AccountState{Sequence: 5, ValidatedLedger: 1000, BalanceDrops: 25_000_000}
	return key
}

// A queued sweep of the deposit's XRP to the treasury, as the planner writes it.
func (s *sweepFixture) sweep(t *testing.T, amount string, maxFeeDrops int64) uuid.UUID {
	t.Helper()
	return s.sweepOf(t, s.deposit, s.assetID, amount, fmt.Sprint(maxFeeDrops))
}

func (s *sweepFixture) sweepOf(
	t *testing.T, deposit outbound.DepositKey, assetID uuid.UUID, amount, maxFeeDrops string,
) uuid.UUID {
	t.Helper()
	id := uuid.New()
	mustExec(t, s.db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, kind, source_wallet_id, source_address,
			max_fee_atomic, amount, destination_type, destination_address, fee_policy, status,
			max_attempts, next_attempt_at, requested_by, created_at, updated_at
		) SELECT ?, asset.blockchain_id, asset.id, 'sweep', ?, ?, ?::numeric,
		         ?::numeric, 'address', ?, 'normal', 'queued', 20, clock_timestamp(), 'xrpl-test',
		         clock_timestamp(), clock_timestamp()
		    FROM chain_assets AS asset WHERE asset.id = ?`,
		id, deposit.WalletID, deposit.Address, maxFeeDrops, amount, treasuryAddress, assetID)
	return id
}

// The sweep instance as the binary runs it, as the runtime role, at the payouts' fee.
func (s *sweepFixture) withWorker(t *testing.T, feeDrops int64, run func(worker *SweepWorker)) {
	t.Helper()
	testutil.WithPostgresRole(t, s.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := NewStore(runtime)
		if err != nil {
			t.Fatal(err)
		}
		worker, err := NewSweepWorker(store, s.node, s.keys, WorkerConfig{
			Owner: SweepOwner, ProviderID: "rippled", NetworkIDs: []uuid.UUID{s.blockchainID},
			LeaseDuration: 5 * time.Minute, LedgerWindow: LedgerWindow, FeeDrops: feeDrops,
		})
		if err != nil {
			t.Fatal(err)
		}
		run(worker)
	})
}

func (s *sweepFixture) cycle(t *testing.T) error {
	t.Helper()
	var err error
	s.withWorker(t, sweepFeeDrops, func(worker *SweepWorker) { err = worker.ProcessNext(context.Background()) })
	return err
}

func (s *sweepFixture) run(t *testing.T) {
	t.Helper()
	if err := s.cycle(t); err != nil {
		t.Fatalf("a sweep cycle: %v", err)
	}
}

// status/attempts/failure or last error/intents of the row.
func (s *sweepFixture) state(t *testing.T, id uuid.UUID) string {
	t.Helper()
	return s.scalar(t, `
		SELECT status || '/' || attempt_count || '/' || COALESCE(failure_code, last_error, '-') || '/' ||
		       (SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = w.id)
		  FROM withdrawals AS w WHERE id = ?`, id)
}

// Every hold the row took, purpose:status:drops in purpose order.
func (s *sweepFixture) holds(t *testing.T, id uuid.UUID) string {
	t.Helper()
	return s.scalar(t, `
		SELECT COALESCE(string_agg(purpose || ':' || status || ':' || (amount * 1000000)::bigint, ',' ORDER BY purpose),
		       '-')
		  FROM withdrawal_reservations WHERE withdrawal_id = ?`, id)
}

func (s *sweepFixture) lastError(t *testing.T, id uuid.UUID) string {
	t.Helper()
	return s.scalar(t, `SELECT COALESCE(last_error, '-') FROM withdrawals WHERE id = ?`, id)
}

func TestAnXRPLSweepLeavesItsDepositUnderItsOwnKeyAndSequenceAndHoldsOnlyItsFee(t *testing.T) {
	t.Parallel()
	s := newSweepFixture(t)
	// With the treasury's payout alone due, a cycle asks the node nothing.
	s.run(t)
	if len(s.node.asked) != 0 {
		t.Fatalf("an idle sweep cycle asked the node for %v", s.node.asked)
	}
	id := s.sweep(t, sweepAmount, sweepFeeDrops)
	s.run(t)

	if got := s.state(t, id); got != "broadcast/1/-/1" {
		t.Fatalf("the sweep is %s, want broadcast on its first attempt", got)
	}
	// No principal: 23.99998 XRP leaves the deposit, not the ledger.
	if got := s.holds(t, id); got != fmt.Sprintf("network_fee:active:%d", sweepFeeDrops) {
		t.Fatalf("the sweep holds %s, want its fee alone", got)
	}
	want := s.deposit.Reference() + "|" + s.deposit.Address + "|5|1020|20|23999980|" + treasuryAddress
	if got := s.scalar(t, `
		SELECT signer_key_reference || '|' || xrpl_source_address || '|' || xrpl_account_sequence || '|' ||
		       xrpl_last_ledger_sequence || '|' || xrpl_fee_drops || '|' || xrpl_amount_drops || '|' ||
		       xrpl_destination_address
		  FROM signed_transaction_intents WHERE withdrawal_id = ?`, id); got != want {
		t.Fatalf("the intent records %s, want %s: the deposit's key, account and sequence, the window and the fee", got,
			want)
	}
	if len(s.node.sent) != 1 {
		t.Fatalf("the node was handed %d sends, want 1", len(s.node.sent))
	}
	raw, err := hex.DecodeString(s.node.sent[0])
	if err != nil {
		t.Fatal(err)
	}
	// Decoded, not trusted: exactly this payment, signed by the deposit's own key.
	if err := VerifySignedPayment(raw, map[string]any{
		"TransactionType": "Payment", "Account": s.deposit.Address, "Destination": treasuryAddress,
		"Amount": "23999980", "Fee": "20", "Sequence": uint32(5), "LastLedgerSequence": uint32(1020),
	}); err != nil {
		t.Fatalf("the sent bytes: %v", err)
	}
	if got := s.scalar(t, `
		SELECT xrp_balance_drops || '/' || owner_count || '/' || observed_ledger FROM xrpl_account_reserves
		 WHERE blockchain_id = ? AND account_address = ?`, s.blockchainID, s.deposit.Address); got != "25000000/0/1000" {
		t.Fatalf("the deposit's reserve reading is %s, want its live account", got)
	}
	if !slices.Equal(s.node.asked, []string{treasuryAddress, s.deposit.Address}) {
		t.Fatalf("the node was asked for %v, want the treasury before the claim and the deposit after", s.node.asked)
	}
	// The treasury's payout is the other instance's: unclaimed and unnamed.
	if got := s.state(t, s.withdrawalID); got != "queued/0/-/0" {
		t.Fatalf("the payout is %s, want untouched", got)
	}
}

// An owner object or a voted reserve that grew since planning leaves the deposit unable to keep its reserve.
func TestASweepWhoseDepositNoLongerKeepsItsReserveFailsUnsignedAndUncharged(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		account AccountState
		want    string
	}{
		{"its owner count grew", AccountState{Sequence: 5, ValidatedLedger: 1000, BalanceDrops: 25_000_000,
			OwnerCount: 1}, "failed/1/" + SweepStaleCode + "/0"},
		{"it holds a drop less", AccountState{Sequence: 5, ValidatedLedger: 1000, BalanceDrops: 24_999_999},
			"failed/1/" + SweepStaleCode + "/0"},
		{"it keeps its reserve to the drop", AccountState{Sequence: 5, ValidatedLedger: 1000,
			BalanceDrops: 25_000_000}, "broadcast/1/-/1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s := newSweepFixture(t)
			s.node.accounts[s.deposit.Address] = c.account
			id := s.sweep(t, sweepAmount, sweepFeeDrops)
			s.run(t)
			if got := s.state(t, id); got != c.want {
				t.Fatalf("the sweep is %s, want %s", got, c.want)
			}
			if c.want != "broadcast/1/-/1" && (len(s.node.sent) != 0 || s.holds(t, id) != "-") {
				t.Fatalf("a stale sweep sent %d and holds %s", len(s.node.sent), s.holds(t, id))
			}
		})
	}
}

func TestASweepWhoseFeePassesItsCeilingFailsUnsigned(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		feeDrops int64
		want     string
	}{{sweepFeeDrops + 1, "failed/1/" + SweepStaleCode + "/0"}, {sweepFeeDrops, "broadcast/1/-/1"}} {
		t.Run(fmt.Sprint(c.feeDrops), func(t *testing.T) {
			t.Parallel()
			s := newSweepFixture(t)
			// Funds to spare, so the fee's ceiling alone decides.
			s.node.accounts[s.deposit.Address] = AccountState{Sequence: 5, ValidatedLedger: 1000, BalanceDrops: 30_000_000}
			id := s.sweep(t, sweepAmount, sweepFeeDrops)
			s.withWorker(t, c.feeDrops, func(worker *SweepWorker) {
				if err := worker.ProcessNext(context.Background()); err != nil {
					t.Fatal(err)
				}
			})
			if got := s.state(t, id); got != c.want {
				t.Fatalf("at %d drops the sweep is %s, want %s", c.feeDrops, got, c.want)
			}
		})
	}
}

// What the treasury refuses holds a sweep unclaimed, named, spending no attempt, even while another sweep goes;
// neither the payout nor a deferred sweep is named.
func TestWhatTheTreasuryRefusesHoldsASweepUnclaimedAndNamed(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name     string
		treasury func(*sweepNode)
		amount   string
		// The sweep of amount, and another of half an XRP queued behind it.
		want, small string
	}{
		{"it requires a destination tag", func(n *sweepNode) { n.setFlags(lsfRequireDestTag) }, sweepAmount,
			"queued/0/" + TreasuryNeedsTag + "/0", "queued/0/" + TreasuryNeedsTag + "/0"},
		{"it requires deposit authorization", func(n *sweepNode) { n.setFlags(lsfDepositAuth) }, sweepAmount,
			"queued/0/" + TreasuryNeedsAuth + "/0", "queued/0/" + TreasuryNeedsAuth + "/0"},
		{"it is unfunded and the sweep is below the base reserve", func(n *sweepNode) {
			delete(n.accounts, treasuryAddress)
		}, "0.999999", "queued/0/" + TreasuryUnfunded + "/0", "queued/0/" + TreasuryUnfunded + "/0"},
		{"it is unfunded and the sweep creates it", func(n *sweepNode) { delete(n.accounts, treasuryAddress) },
			"1", "broadcast/1/-/1", "queued/0/" + TreasuryUnfunded + "/0"},
		{"the node's fee floor is above the fee", func(n *sweepNode) { n.reserve.FeeFloorDrops = sweepFeeDrops + 1 },
			sweepAmount, "queued/0/" + feeFloorHeldBackCode + "/0", "queued/0/" + feeFloorHeldBackCode + "/0"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s := newSweepFixture(t)
			c.treasury(s.node)
			id := s.sweep(t, c.amount, sweepFeeDrops)
			small := s.sweepOf(t, s.depositAt(t, 9), s.assetID, "0.5", "20")
			// Another deposit's sweep, deferred: it keeps why its last attempt ended until it is due again.
			deferred := s.sweepOf(t, s.depositAt(t, 8), s.assetID, sweepAmount, "20")
			mustExec(t, s.db, `UPDATE withdrawals SET next_attempt_at = now() + interval '1 hour',
				last_error = 'rpc_estimate_failed', last_error_at = now() WHERE id = ?`, deferred)
			s.run(t)
			if got, other := s.state(t, id), s.state(t, small); got != c.want || other != c.small {
				t.Fatalf("the sweeps are %s and %s, want %s and %s", got, other, c.want, c.small)
			}
			if payout, other := s.lastError(t, s.withdrawalID), s.lastError(t, deferred); payout != "-" ||
				other != "rpc_estimate_failed" {
				t.Fatalf("the sweep instance named the treasury's payout %s and a deferred sweep %s", payout, other)
			}
		})
	}
}

func (n *sweepNode) setFlags(flags uint32) {
	treasury := n.accounts[treasuryAddress]
	treasury.Flags = flags
	n.accounts[treasuryAddress] = treasury
}

// An unanswered read spends nothing: the treasury's before the claim, the deposit's after it, refunded.
func TestASweepWaitsUnchargedOnAReadItCannotTrust(t *testing.T) {
	t.Parallel()
	unanswered := errors.New("XRPL account_info returned HTTP 503")
	s := newSweepFixture(t)
	id := s.sweep(t, sweepAmount, sweepFeeDrops)
	s.node.unread[treasuryAddress] = unanswered
	if err := s.cycle(t); !errors.Is(err, unanswered) {
		t.Fatalf("an unanswered treasury read = %v", err)
	}
	if got := s.state(t, id); got != "queued/0/-/0" {
		t.Fatalf("after the treasury's read failed the sweep is %s, want unclaimed", got)
	}
	delete(s.node.unread, treasuryAddress)

	s.node.unread[s.deposit.Address] = unanswered
	if err := s.cycle(t); !errors.Is(err, unanswered) {
		t.Fatalf("an unanswered deposit read = %v", err)
	}
	if got := s.state(t, id); got != "queued/0/rpc_estimate_failed/0" {
		t.Fatalf("after the deposit's read failed the sweep is %s, want deferred and refunded", got)
	}
	delete(s.node.unread, s.deposit.Address)

	// A node past the scanner's last ledger by more than a signing may count from: no reading is recorded either.
	s.node.accounts[s.deposit.Address] = AccountState{Sequence: 5, ValidatedLedger: 1000 + MaxLedgerLead + 1,
		BalanceDrops: 25_000_000}
	s.run(t)
	if got := s.state(t, id); got != "queued/0/"+outbound.CheckpointUnavailableCode+"/0" {
		t.Fatalf("ahead of the scanner the sweep is %s, want deferred and refunded", got)
	}
	if got := s.scalar(t, `SELECT count(*) FROM xrpl_account_reserves WHERE account_address = ?`,
		s.deposit.Address); got != "0" {
		t.Fatalf("a reading past the scanner was recorded: %s rows", got)
	}

	// No account at the node is an answer: the attempt is spent, so a deposit never shown ends the sweep.
	delete(s.node.accounts, s.deposit.Address)
	if err := s.cycle(t); !errors.Is(err, ErrAccountNotFound) {
		t.Fatalf("a deposit the node does not show = %v", err)
	}
	if got := s.state(t, id); got != "queued/1/"+depositNotFoundCode+"/0" {
		t.Fatalf("with no deposit account the sweep is %s, want its attempt spent", got)
	}
}

// A sweep waits unclaimed and named while the ledger's XRP cannot hold the fee signing holds.
func TestASweepWaitsUnclaimedWhileTheLedgerCannotHoldItsFee(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		left int64
		want string
	}{{sweepFeeDrops - 1, "queued/0/" + insufficientBalanceCode + "/0"}, {sweepFeeDrops, "broadcast/1/-/1"}} {
		t.Run(fmt.Sprint(c.left), func(t *testing.T) {
			t.Parallel()
			s := newSweepFixture(t)
			// A payout holds all of the ledger's 1000 XRP, with its 12-drop fee, but the drops left.
			mustExec(t, s.db, `UPDATE withdrawals SET next_attempt_at = now() + interval '1 hour' WHERE id = ?`,
				s.withdrawalID)
			amount := decimal.NewFromInt(1_000_000_000 - 12 - c.left).Shift(-xrpDecimals).String()
			mustExec(t, s.db, `
				INSERT INTO withdrawals (
					id, blockchain_id, chain_asset_id, amount, destination_type,
					destination_address, fee_policy, status, max_attempts, next_attempt_at, requested_by, created_at,
					updated_at, external_id
				) VALUES (?, ?, ?, ?::numeric, 'address', ?, 'normal', 'queued', 10, now(), 'xrpl-test', now(),
					now(), gen_random_uuid()::text)`, uuid.New(), s.blockchainID, s.assetID, amount, destinationAddress)
			payout := s.claim(t)
			if _, err := s.store.PrepareSignedTransaction(
				context.Background(), payout.Lease, s.signer, s.request(7, 1000)); err != nil {
				t.Fatalf("sign the payout that holds the ledger: %v", err)
			}
			id := s.sweep(t, sweepAmount, sweepFeeDrops)
			s.run(t)
			if got := s.state(t, id); got != c.want {
				t.Fatalf("with %d drops left the sweep is %s, want %s", c.left, got, c.want)
			}
		})
	}
}

// A sweep moves XRP alone, to the bound treasury, under a drop ceiling, while its policy stands: one that does not
// load ends at once unsigned, rather than parking for every attempt in front of the sweeps behind it, and the planner
// plans its wallet again.
func TestASweepTheLaneCannotSignAsPlannedIsNeverSigned(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		sweep func(*testing.T, *sweepFixture) uuid.UUID
	}{
		// Its 5 units would sign as 5 XRP. Written with the guards off: nothing admits such an asset.
		{"an asset that is not XRP", func(t *testing.T, s *sweepFixture) uuid.UUID {
			other := uuid.New()
			testutil.WithTriggersDisabled(t, s.db, "chain_assets", func(tx *gorm.DB) {
				mustExec(t, tx, `
					INSERT INTO chain_assets (id, blockchain_id, coin_id, asset_key, standard, amount_model, decimals,
					       identity, registered_revision, state, deposit_enabled, withdraw_enabled, verified_position)
					SELECT ?, blockchain_id, coin_id, 'not-xrp', 'evm_erc20', amount_model, decimals, '{}'::jsonb,
					       registered_revision, state, deposit_enabled, withdraw_enabled, verified_position
					  FROM chain_assets WHERE id = ?`, other, s.assetID)
			})
			mustExec(t, s.db, `
				INSERT INTO chain_sweep_policies (chain_asset_id, blockchain_id, minimum_sweep_amount, retain_amount,
				       changed_by, change_reason)
				VALUES (?, ?, 0.000001, 0, 'xrpl-test', 'test')`, other, s.blockchainID)
			id := s.sweep(t, "5", sweepFeeDrops)
			testutil.WithTriggersDisabled(t, s.db, "withdrawals", func(tx *gorm.DB) {
				mustExec(t, tx, `UPDATE withdrawals SET chain_asset_id = ? WHERE id = ?`, other, id)
			})
			return id
		}},
		{"a treasury re-bound since it was planned", func(t *testing.T, s *sweepFixture) uuid.UUID {
			id := s.sweep(t, sweepAmount, sweepFeeDrops)
			audit := uuid.New()
			mustExec(t, s.db, `
				INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata,
				       occurred_at)
				VALUES (?, 'system', 'rebind-test', 'chain_signer_binding.rebind', 'blockchain', ?, '{}'::jsonb, now())`,
				audit, s.blockchainID.String())
			if err := s.db.Transaction(func(tx *gorm.DB) error {
				if err := tx.Exec(`
					INSERT INTO chain_signer_binding_revisions (blockchain_id, revision, previous_signer_profile,
					       previous_derivation_scheme, previous_coin_type, previous_main_address,
					       previous_main_derivation_path, signer_profile, derivation_scheme, coin_type, main_address,
					       main_derivation_path, audit_event_id, created_by, change_reason)
					VALUES (?, 1, 'local', 'xrpl', 144, ?, 'm/44h/144h/0h/0/0', 'local', 'xrpl', 144, ?,
					       'm/44h/144h/0h/0/0', ?, 'dba', 'hand edit')`,
					s.blockchainID, treasuryAddress, destinationAddress, audit).Error; err != nil {
					return err
				}
				return tx.Exec(`UPDATE chain_signer_bindings SET main_address = ?, created_by = 'dba',
					change_reason = 'hand edit' WHERE blockchain_id = ?`, destinationAddress, s.blockchainID).Error
			}); err != nil {
				t.Fatalf("re-bind the treasury: %v", err)
			}
			s.node.accounts[destinationAddress] = s.node.accounts[treasuryAddress]
			return id
		}},
		{"a fee ceiling past any drop count", func(t *testing.T, s *sweepFixture) uuid.UUID {
			return s.sweepOf(t, s.deposit, s.assetID, sweepAmount, "9223372036854775808")
		}},
		{"its policy removed", func(t *testing.T, s *sweepFixture) uuid.UUID {
			id := s.sweep(t, sweepAmount, sweepFeeDrops)
			mustExec(t, s.db, `DELETE FROM chain_sweep_policies WHERE chain_asset_id = ?`, s.assetID)
			return id
		}},
		// A person's off keeps the row, which then admits no signing.
		{"its policy switched off", func(t *testing.T, s *sweepFixture) uuid.UUID {
			id := s.sweep(t, sweepAmount, sweepFeeDrops)
			mustExec(t, s.db, `UPDATE chain_sweep_policies SET enabled = false WHERE chain_asset_id = ?`, s.assetID)
			return id
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s := newSweepFixture(t)
			id := c.sweep(t, s)
			if err := s.cycle(t); err != nil {
				t.Fatalf("a cycle over the sweep = %v, want it ended quietly", err)
			}
			if got := s.state(t, id); got != "failed/1/"+outbound.SweepNotAdmittedCode+"/0" || len(s.node.sent) != 0 ||
				s.holds(t, id) != "-" {
				t.Fatalf("the sweep is %s holding %s having sent %d, want ended unsigned and uncharged", got,
					s.holds(t, id), len(s.node.sent))
			}
		})
	}
}

// The sweep behind one that no longer loads is signed on the next cycle: nothing parks in front of it.
func TestASweepThatNoLongerLoadsNeverStandsInFrontOfTheNext(t *testing.T) {
	t.Parallel()
	s := newSweepFixture(t)
	unloadable := s.sweepOf(t, s.deposit, s.assetID, sweepAmount, "9223372036854775808")
	next := s.sweepOf(t, s.depositAt(t, 8), s.assetID, sweepAmount, fmt.Sprint(sweepFeeDrops))
	s.run(t)
	s.run(t)
	if got := s.state(t, unloadable); got != "failed/1/"+outbound.SweepNotAdmittedCode+"/0" {
		t.Fatalf("the unloadable sweep is %s, want ended unsigned", got)
	}
	if got := s.state(t, next); got != "broadcast/1/-/1" {
		t.Fatalf("the sweep behind it is %s, want sent on the second cycle", got)
	}
}

// A key deriving another address signs nothing, and that wallet's asset is set aside at once.
func TestADepositKeyThatDerivesAnotherAddressSetsItsAssetAside(t *testing.T) {
	t.Parallel()
	s := newSweepFixture(t)
	mustExec(t, s.db, `UPDATE wallets SET derivation_path = ? WHERE id = ?`, "m/44'/144'/0'/0/8", s.deposit.WalletID)
	id := s.sweep(t, sweepAmount, sweepFeeDrops)
	s.run(t)
	if got := s.state(t, id); got != "failed/1/"+DepositKeyMismatchCode+"/0" || len(s.node.sent) != 0 {
		t.Fatalf("the sweep is %s having sent %d, want failed unsigned", got, len(s.node.sent))
	}
	if got := s.scalar(t, `
		SELECT lane || '/' || CASE WHEN quarantined_at IS NULL THEN 'counting' ELSE 'operator_attention' END || '/' || failure_code FROM lane_item_quarantine
		 WHERE item_id = ? AND chain_asset_id = ?`, s.deposit.WalletID, s.assetID); got !=
		"sweep_item/operator_attention/"+DepositKeyMismatchCode {
		t.Fatalf("the wallet's asset is %s, want set aside for an operator", got)
	}
}

// Each account has its own sequence lane: a treasury payout's live send at 5 does not move the deposit off its own 5.
func TestADepositSignsAtItsOwnSequence(t *testing.T) {
	t.Parallel()
	s := newSweepFixture(t)
	payout := s.claim(t)
	prepared, err := s.store.PrepareSignedTransaction(context.Background(), payout.Lease, s.signer, s.request(5, 1000))
	if err != nil {
		t.Fatalf("sign the payout: %v", err)
	}
	if _, err := s.store.Broadcast(context.Background(), prepared, 0,
		func(context.Context, string) (SendOutcome, string, error) { return SendAccepted, "rippled-1", nil }); err != nil {
		t.Fatal(err)
	}
	id := s.sweep(t, sweepAmount, sweepFeeDrops)
	s.run(t)
	if got := s.scalar(t, `SELECT xrpl_account_sequence::text FROM signed_transaction_intents WHERE withdrawal_id = ?`,
		id); got != "5" {
		t.Fatalf("the sweep signed at %s, want the deposit's own 5", got)
	}
}

// At a deposit, recovery judges a sweep's unseen send by the deposit's sequence, never the treasury's.
func TestASweepsUnseenSendIsJudgedAtItsDepositsSequence(t *testing.T) {
	t.Parallel()
	const (
		requeued = "queued - holds=0 cases=none"
		held     = "queued - holds=1 cases=operator_attention:" + sequenceUsedUnseenCode
	)
	for _, c := range []struct {
		name    string
		deposit uint32
		want    string
	}{
		{"the deposit still waits at its sequence", 5, requeued},
		{"the deposit used it and nothing recorded did", 6, held},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s := newSweepFixture(t)
			id := s.sweep(t, sweepAmount, sweepFeeDrops)
			s.node.outcome = SendAmbiguous
			s.run(t)
			s.ingestThrough(t, closedAfter(1020))
			// The treasury at a sequence below the sweep's: read in its place, it would requeue every case.
			s.node.accounts[treasuryAddress] = AccountState{Sequence: 1, ValidatedLedger: 1022, BalanceDrops: 50_000_000}
			s.node.accounts[s.deposit.Address] = AccountState{Sequence: c.deposit, ValidatedLedger: 1022,
				BalanceDrops: 25_000_000}
			s.node.asked = nil
			s.withWorker(t, sweepFeeDrops, func(worker *SweepWorker) {
				if err := worker.Recover(context.Background()); err != nil {
					t.Fatalf("recover: %v", err)
				}
			})
			if got := s.heldState(t, id); got != c.want {
				t.Fatalf("the sweep is %s, want %s", got, c.want)
			}
			if !slices.Equal(s.node.asked, []string{s.deposit.Address}) {
				t.Fatalf("recovery asked the node for %v, want the deposit alone", s.node.asked)
			}
		})
	}
}

// Recovery judges a sweep only by its own deposit's reading: when another replica takes the first candidate between the
// two passes, the next one, another deposit's, waits for its own account's answer.
// A deposit account the node does not answer for is passed over for the pass, never waited on: the stranded sweep of
// another deposit is recovered beside it, and the unread account is named.
func TestAnUnreadDepositAccountNeverHoldsBackAnotherSweepsRecovery(t *testing.T) {
	t.Parallel()
	s := newSweepFixture(t)
	first := s.sweep(t, sweepAmount, sweepFeeDrops)
	second := s.depositAt(t, 8)
	other := s.sweepOf(t, second, s.assetID, sweepAmount, "20")
	s.node.outcome = SendAmbiguous
	s.run(t)
	s.run(t)
	s.ingestThrough(t, closedAfter(1020))
	s.node.unread[s.deposit.Address] = errors.New("the node does not answer for this account")
	// Read past its window, still at the sequence its send took: nothing used it.
	s.node.accounts[second.Address] = AccountState{Sequence: 5, ValidatedLedger: 1022, BalanceDrops: 25_000_000}
	var err error
	s.withWorker(t, sweepFeeDrops, func(worker *SweepWorker) { err = worker.Recover(context.Background()) })
	if err == nil || !strings.Contains(err.Error(), s.deposit.Address) {
		t.Fatalf("recover = %v, want the unread deposit named", err)
	}
	if got := s.heldState(t, other); got != "queued - holds=0 cases=none" {
		t.Fatalf("the other deposit's sweep is %s, want recovered beside the unread one", got)
	}
	if got := s.heldState(t, first); got != "broadcast - holds=1 cases=none" {
		t.Fatalf("the unread deposit's sweep is %s, want left for a pass that reads its account", got)
	}
}

func TestRecoveryNeverJudgesASweepByAnotherDepositsSequence(t *testing.T) {
	t.Parallel()
	s := newSweepFixture(t)
	first := s.sweep(t, sweepAmount, sweepFeeDrops)
	other := s.sweepOf(t, s.depositAt(t, 8), s.assetID, sweepAmount, "20")
	s.node.outcome = SendAmbiguous
	s.run(t)
	s.run(t)
	s.ingestThrough(t, closedAfter(1020))
	lock := s.db.Begin()
	defer lock.Rollback()
	recovery := *s.store
	recovery.sweeps = true
	err := recovery.Recover(context.Background(), "recovery-1", []uuid.UUID{s.blockchainID}, 0,
		func(_ context.Context, address string) (AccountState, error) {
			if address != s.deposit.Address {
				t.Fatalf("recovery asked first for %s, want the older sweep's deposit", address)
			}
			// Another replica takes the first sweep; that deposit used its sequence, so its sweep would be held.
			if err := lock.Exec(`SELECT 1 FROM withdrawals WHERE id = ? FOR UPDATE`, first).Error; err != nil {
				t.Fatal(err)
			}
			return AccountState{Sequence: 6, ValidatedLedger: 1022, BalanceDrops: 25_000_000}, nil
		})
	if !errors.Is(err, ErrNothingToRecover) {
		t.Fatalf("recover = %v, want ErrNothingToRecover", err)
	}
	if got := s.heldState(t, other); got != "broadcast - holds=1 cases=none" {
		t.Fatalf("the other deposit's sweep is %s, want left for its own account's reading", got)
	}
}

// The treasury takes a sweep unless it refuses its flags, or it does not exist and the sweep cannot create it.
func TestTheTreasuryRefusesASweepByItsFlagsOrByTheBaseReserve(t *testing.T) {
	t.Parallel()
	unfunded, unanswered := fmt.Errorf("%w: actNotFound", ErrAccountNotFound), errors.New("HTTP 503")
	for _, c := range []struct {
		flags   uint32
		readErr error
		amount  int64
		want    string
	}{
		{0, nil, 1, ""},
		{lsfRequireDestTag, nil, 1, TreasuryNeedsTag},
		{lsfDepositAuth, nil, 1, TreasuryNeedsAuth},
		{0, unfunded, 999_999, TreasuryUnfunded},
		{0, unfunded, 1_000_000, ""},
	} {
		if got, err := TreasuryRefusal(c.flags, c.readErr, c.amount, 1_000_000); err != nil || got != c.want {
			t.Fatalf("flags %#x, %v, %d drops: %q (%v), want %q", c.flags, c.readErr, c.amount, got, err, c.want)
		}
	}
	if got, err := TreasuryRefusal(0, unanswered, 1, 1_000_000); !errors.Is(err, unanswered) || got != "" {
		t.Fatalf("an unanswered read: %q (%v), want the read's error", got, err)
	}
}

// At the claim, a sweep whose rejected send's window closed is held once the deposit used that sequence.
func TestAQueuedSweepWhoseSequenceTheDepositUsedIsHeldAtItsClaim(t *testing.T) {
	t.Parallel()
	s := newSweepFixture(t)
	id := s.sweep(t, sweepAmount, sweepFeeDrops)
	s.node.outcome = SendRejected
	s.run(t)
	s.ingestThrough(t, closedAfter(1020))
	s.node.outcome = SendAccepted
	s.node.accounts[treasuryAddress] = AccountState{Sequence: 1, ValidatedLedger: 1022, BalanceDrops: 50_000_000}
	s.node.accounts[s.deposit.Address] = AccountState{Sequence: 6, ValidatedLedger: 1022, BalanceDrops: 25_000_000}
	s.run(t)
	if got := s.heldState(t, id) + " | " + s.lastError(t, id) + " | " + s.attemptsOf(t, id); got !=
		"queued - holds=1 cases=operator_attention:"+sequenceUsedUnseenCode+" | "+sequenceUsedUnseenCode+" | 2" {
		t.Fatalf("the sweep is %s, want held for an operator on its second attempt", got)
	}
	if len(s.node.sent) != 1 {
		t.Fatalf("the node was handed %d sends, want the first alone", len(s.node.sent))
	}
}

// Each instance recovers its own kinds: a claim that died before signing is the sweep instance's to requeue.
func TestEachInstanceRecoversItsOwnKinds(t *testing.T) {
	t.Parallel()
	s := newSweepFixture(t)
	id := s.sweep(t, sweepAmount, sweepFeeDrops)
	mustExec(t, s.db, `UPDATE withdrawals SET next_attempt_at = now() + interval '1 hour' WHERE id = ?`, s.withdrawalID)
	// A claim whose lease lapsed before it signed anything.
	mustExec(t, s.db, `
		UPDATE withdrawals
		   SET status = 'signing', next_attempt_at = NULL, lease_owner = ?,
		       lease_acquired_at = now() - interval '2 minutes', lease_expires_at = now() - interval '1 second',
		       lease_fencing_token = lease_fencing_token + 1, attempt_count = attempt_count + 1, last_attempt_at = now()
		 WHERE id = ?`, SweepOwner, id)
	if err := s.store.Recover(context.Background(), "xrpl-worker", []uuid.UUID{s.blockchainID}, 0,
		untouchedTreasury); !errors.Is(err, ErrNothingToRecover) {
		t.Fatalf("the treasury instance's recovery = %v, want nothing of its own", err)
	}
	if got := s.state(t, id); got != "signing/1/-/0" {
		t.Fatalf("the treasury instance moved the sweep to %s", got)
	}
	s.withWorker(t, sweepFeeDrops, func(worker *SweepWorker) {
		if err := worker.Recover(context.Background()); err != nil {
			t.Fatalf("the sweep instance's recovery: %v", err)
		}
	})
	if got := s.state(t, id); got != "queued/1/"+unsignedClaimCode+"/0" {
		t.Fatalf("the sweep instance left the sweep %s, want requeued", got)
	}
}

// The treasury instance asks nothing of a sweep: it names none, reads no node for one, and a sweep's fee hold, which
// its deposit pays, never holds a payout back.
func TestTheTreasuryInstanceLeavesSweepsAlone(t *testing.T) {
	t.Parallel()
	s := newSweepFixture(t)
	id := s.sweep(t, sweepAmount, sweepFeeDrops)
	ctx, networks := context.Background(), []uuid.UUID{s.blockchainID}
	if err := s.store.markWaiting(ctx, networks, feeFloorHeldBackCode); err != nil {
		t.Fatal(err)
	}
	if payout, sweep := s.lastError(t, s.withdrawalID), s.lastError(t, id); payout != feeFloorHeldBackCode ||
		sweep != "-" {
		t.Fatalf("the treasury's wait named the payout %s and the sweep %s", payout, sweep)
	}
	// The treasury holds the payout and its fee above its reserve to the drop, read just now.
	if err := s.store.RecordReserve(ctx, ReserveObservation{
		BlockchainID: s.blockchainID, Address: treasuryAddress, BalanceDrops: 1_000_000 + 12_500_000 + 12,
		BaseDrops: 1_000_000, IncrementDrops: 200_000, ObservedLedger: 1000,
	}); err != nil {
		t.Fatal(err)
	}
	mustExec(t, s.db, `UPDATE withdrawals SET next_attempt_at = now() + interval '1 hour' WHERE id = ?`, s.withdrawalID)
	if needed, err := s.store.needsTreasuryRead(ctx, networks, treasuryAddress, true); err != nil || needed {
		t.Fatalf("a due sweep alone asks the treasury's node: %v, %v", needed, err)
	}
	mustExec(t, s.db, `UPDATE withdrawals SET next_attempt_at = now() WHERE id = ?`, s.withdrawalID)

	// The sweep's 20 drops, which its deposit pays, are no part of what the treasury must keep.
	s.run(t)
	if got := s.holds(t, id); got != fmt.Sprintf("network_fee:active:%d", sweepFeeDrops) {
		t.Fatalf("the signed sweep holds %s", got)
	}
	execution, err := s.store.claimFundable(ctx, "xrpl-worker", networks, time.Minute, 12, false)
	if err != nil || execution.Lease.WithdrawalID != s.withdrawalID {
		t.Fatalf("the payout the treasury can fund was not claimed: %v", err)
	}
}

// A sweep says nothing of what the treasury can send, so it never records or lifts the treasury's refusal.
func TestASweepLeavesTheTreasurysRefusalAsItFoundIt(t *testing.T) {
	t.Parallel()
	s := newSweepFixture(t)
	if err := treasurycustody.RecordTransferRefusal(context.Background(), s.db, s.blockchainID, s.assetID); err != nil {
		t.Fatal(err)
	}
	refusedAt := s.scalar(t, `SELECT refused_at::text FROM treasury_transfer_refusals WHERE chain_asset_id = ?`,
		s.assetID)
	signed := s.sweep(t, sweepAmount, sweepFeeDrops)
	s.run(t)
	if got := s.state(t, signed); got != "broadcast/1/-/1" {
		t.Fatalf("the sweep is %s, want sent", got)
	}
	if got := s.scalar(t, `SELECT COALESCE(max(refused_at)::text, 'lifted') FROM treasury_transfer_refusals
		 WHERE chain_asset_id = ?`, s.assetID); got != refusedAt {
		t.Fatalf("after a sweep the treasury's refusal reads %s, want %s", got, refusedAt)
	}
}

func TestTheSweepInstanceRunsItsOwnLoops(t *testing.T) {
	t.Parallel()
	worker := &SweepWorker{}
	var names []string
	for _, task := range worker.Tasks(TaskConfig{}) {
		names = append(names, task.Name)
	}
	if want := []string{"canonical-xrpl-sweep-withdrawal-broadcast", "canonical-xrpl-sweep-withdrawal-recovery",
		"canonical-xrpl-sweep-withdrawal-settlement"}; !slices.Equal(names, want) {
		t.Fatalf("the sweep instance runs %v, want %v", names, want)
	}
	for _, task := range worker.Tasks(TaskConfig{}) {
		if task.Do == nil || task.CycleDelay == nil || *task.CycleDelay <= 0 {
			t.Fatalf("%s has no work or never waits", task.Name)
		}
	}
	config := TaskConfig{FeeDrops: sweepFeeDrops}.SweepWorkerConfig(uuid.New())
	keys, err := NewDepositKeys(keywallet.NewBIP44KeyGenerator(depositKeysTestMnemonic, ""))
	if err != nil {
		t.Fatal(err)
	}
	store := &Store{}
	if _, err := NewSweepWorker(store, &sweepNode{}, nil, config); !errors.Is(err, ErrInvalidWorker) {
		t.Fatalf("a sweep instance without deposit keys = %v", err)
	}
	config.NetworkIDs = append(config.NetworkIDs, uuid.New())
	if _, err := NewSweepWorker(store, &sweepNode{}, keys, config); !errors.Is(err, ErrInvalidWorker) {
		t.Fatalf("a sweep instance over two networks = %v", err)
	}
}
