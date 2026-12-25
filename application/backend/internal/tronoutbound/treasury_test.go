package tronoutbound

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	tronaddress "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/address"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	api "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	core "github.com/devforth/fiatless/application/backend/internal/proto/tron/core"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/withdrawalreaper"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

const (
	treasuryMaximumFeeSun = 1_100_000
	// The most the hold admits: the rest of it is the TRC-20 bandwidth ceiling.
	treasuryFeeLimitSun = treasuryMaximumFeeSun - trc20BandwidthCeilingSun
	// The adoption fixture's native payout: 2.5 TRX.
	nativePayoutSun = 2_500_000
	// seedTRC20Payout's payout: 7.5 tokens of six decimals.
	tokenPayoutAtomic = 7_500_000
	plentySun         = 1_000_000_000
)

type treasuryRead struct{ contract, holder string }

type treasuryNode struct {
	trx, tokens int64
	// TRX held at these addresses, read before trx: a gas top-up's deposit.
	held              map[string]int64
	readErr, tokenErr error
	reads             []treasuryRead
	sent              int
	// How the token answers a simulated transfer to recipient; nil passes every one.
	simulate    func(recipient string) error
	simulations int
	recipients  []string
	// What a passing simulation to recipient used; nil is stubEnergy.
	energy func(recipient string) Energy
	// A token whose transfers use stubEnergy whatever energy says.
	cheap string
	// Read at the head; nil is stubPrices.
	prices    *FeePrices
	pricesErr error
	// The token's energy factor.
	factor    int64
	factorErr error
}

func (n *treasuryNode) FeePricesAtHead(context.Context) (FeePrices, error) {
	if n.prices == nil {
		return stubPrices, n.pricesErr
	}
	return *n.prices, n.pricesErr
}

func (n *treasuryNode) EnergyFactor(context.Context, string) (int64, error) {
	return n.factor, n.factorErr
}

func (n *treasuryNode) NowBlock(context.Context) (*api.BlockExtention, error) {
	return &api.BlockExtention{
		Blockid:     make([]byte, 32),
		BlockHeader: &core.BlockHeader{RawData: &core.BlockHeaderRaw{Number: 7}},
	}, nil
}

func (n *treasuryNode) BroadcastRaw(context.Context, []byte) (bool, string, error) {
	n.sent++
	return true, "SUCCESS", nil
}

func (n *treasuryNode) AccountBalanceAtHead(_ context.Context, address string) (*big.Int, error) {
	n.reads = append(n.reads, treasuryRead{holder: address})
	if held, ok := n.held[address]; ok {
		return big.NewInt(held), n.readErr
	}
	return big.NewInt(n.trx), n.readErr
}

func (n *treasuryNode) TRC20BalanceAtHead(_ context.Context, contract, holder string) (*big.Int, error) {
	n.reads = append(n.reads, treasuryRead{contract: contract, holder: holder})
	return big.NewInt(n.tokens), n.tokenErr
}

func (n *treasuryNode) SimulateTRC20Transfer(_ context.Context, _, contract string, data []byte) (Energy, error) {
	n.simulations++
	// transfer(address,uint256): the recipient is the first word's last 20 bytes.
	recipient, err := tronaddress.NewTronAddressFromBytes(append([]byte{0x41}, data[16:36]...))
	if err != nil {
		return Energy{}, err
	}
	n.recipients = append(n.recipients, recipient.String())
	if n.simulate != nil {
		if err := n.simulate(recipient.String()); err != nil {
			return Energy{}, err
		}
	}
	if n.energy == nil || contract == n.cheap {
		return stubEnergy, nil
	}
	return n.energy(recipient.String()), nil
}

func (f adoptionFixture) treasuryWorker(t *testing.T, store *Store, node Node) *Worker {
	t.Helper()
	return f.treasuryWorkerAs(t, store, node, "tron-treasury")
}

func (f adoptionFixture) treasuryWorkerAs(t *testing.T, store *Store, node Node, owner string) *Worker {
	t.Helper()
	worker, err := NewWorker(store, node, f.signer, WorkerConfig{
		Owner: owner, NetworkIDs: f.networks(),
		LeaseDuration: 2 * time.Minute, ExpirationWindow: time.Minute,
		MaximumFeeSun: big.NewInt(treasuryMaximumFeeSun), FeeLimitSun: treasuryFeeLimitSun,
		RetryDelay: 0, ProviderID: "tron-node", Absence: agreeingTronscan{}, DepositKeys: f.keys,
	})
	if err != nil {
		t.Fatalf("build the treasury worker: %v", err)
	}
	return worker
}

// Runs the lane as the role it has in production; the fixture was seeded as the owner.
func (f adoptionFixture) asRuntime(t *testing.T, node Node, run func(store *Store, worker *Worker)) {
	t.Helper()
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := NewStore(runtime)
		if err != nil {
			t.Fatalf("build the runtime store: %v", err)
		}
		run(store, f.treasuryWorker(t, store, node))
	})
}

func (f adoptionFixture) cycle(t *testing.T, worker *Worker, cycles int) {
	t.Helper()
	for index := range cycles {
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("cycle %d: %v", index, err)
		}
	}
}

type trc20Payout struct {
	assetID, withdrawalID uuid.UUID
	contract              string
}

// A 7.5-token payout of a new TRC-20 asset whose ledger holds 1000.
func (f adoptionFixture) seedTRC20Payout(t *testing.T) trc20Payout {
	return f.seedPayoutOfToken(t, 0x33)
}

// Its contract's address is fill repeated.
func (f adoptionFixture) seedPayoutOfToken(t *testing.T, fill byte) trc20Payout {
	t.Helper()
	contract, err := tronaddress.NewTronAddressFromBytes(append([]byte{0x41}, bytes.Repeat([]byte{fill}, 20)...))
	if err != nil {
		t.Fatal(err)
	}
	payout := trc20Payout{
		assetID:  provisioning.DeriveCanonicalAssetID(f.blockchainID, "tron:trc20:"+contract.String()),
		contract: contract.String(),
	}
	coinID, accountID, auditID := uuid.New(), uuid.New(), uuid.New()
	mustExec(t, f.db, `
		INSERT INTO coins (id, code, name, symbol)
		VALUES (?, ?, 'Tether', 'USDT')`, coinID, fmt.Sprintf("usdt-%x-%s", fill, f.blockchainID.String()[:8]))
	mustExec(t, f.db, `
		INSERT INTO chain_assets (
			id, blockchain_id, coin_id, asset_key, standard, amount_model, decimals, identity,
			registered_revision, state, deposit_enabled, withdraw_enabled, verified_position
		) VALUES (?, ?, ?, ?, 'tron_trc20', 'atomic_integer', 6,
			jsonb_build_object('contract_address', ?::text), 1, 'active', true, true, 0)`,
		payout.assetID, f.blockchainID, coinID, "tron:trc20:"+payout.contract, payout.contract)
	mustExec(t, f.db, `
		INSERT INTO ledger_accounts (id, blockchain_id, chain_asset_id, status, metadata)
		VALUES (?, ?, ?, 'active', '{"tron_treasury_test":true}'::jsonb)`,
		accountID, f.blockchainID, payout.assetID)
	mustExec(t, f.db, `
		INSERT INTO audit_events (
			id, actor_type, actor_id, action, target_type, target_id,
			metadata, occurred_at, created_at
		) VALUES (?, 'system', 'tron-treasury-test', 'tron.balance.seed',
			'ledger_account', ?, '{}'::jsonb, now(), now())`, auditID, accountID.String())
	mustExec(t, f.db, `
		INSERT INTO ledger_postings (
			id, ledger_account_id, blockchain_id, chain_asset_id,
			direction, amount, role, source_type, audit_event_id,
			created_by, effective_at, created_at
		) VALUES (?, ?, ?, ?, 'credit', 1000::numeric, 'adjustment',
			'operator_adjustment', ?, 'tron-treasury-test', now(), now())`,
		uuid.New(), accountID, f.blockchainID, payout.assetID, auditID)
	payout.withdrawalID = f.seedPayout(t, payout.assetID, "7.5")
	return payout
}

// Another payout to the fixture's destination, created after the fixture's own.
func (f adoptionFixture) seedPayout(t *testing.T, assetID uuid.UUID, amount string) uuid.UUID {
	t.Helper()
	withdrawalID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id,
			amount, destination_type, destination_address,
			fee_policy, status, next_attempt_at, requested_by, created_at, updated_at, external_id
		) SELECT ?, blockchain_id, ?, ?::numeric, 'address', destination_address,
			'normal', 'queued', now(), 'tron-treasury-test', clock_timestamp(), clock_timestamp(), gen_random_uuid()::text
		    FROM withdrawals WHERE id = ?`,
		withdrawalID, assetID, amount, f.withdrawalID)
	return withdrawalID
}

func (f adoptionFixture) park(t *testing.T, withdrawalID uuid.UUID) {
	t.Helper()
	mustExec(t, f.db, `
		UPDATE withdrawals SET next_attempt_at = clock_timestamp() + interval '1 hour'
		 WHERE id = ?`, withdrawalID)
}

// Brings the asset's posted ledger balance to exactly amount, as an operator adjustment would.
func (f adoptionFixture) setLedger(t *testing.T, assetID uuid.UUID, amount string) {
	t.Helper()
	auditID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO audit_events (
			id, actor_type, actor_id, action, target_type, target_id,
			metadata, occurred_at, created_at
		) SELECT ?, 'system', 'tron-treasury-test', 'tron.balance.adjust',
			'ledger_account', id::text, '{}'::jsonb, now(), now()
		  FROM ledger_accounts WHERE chain_asset_id = ?`, auditID, assetID)
	mustExec(t, f.db, `
		INSERT INTO ledger_postings (
			id, ledger_account_id, blockchain_id, chain_asset_id,
			direction, amount, role, source_type, audit_event_id,
			created_by, effective_at, created_at
		)
		SELECT gen_random_uuid(), account.id, account.blockchain_id, account.chain_asset_id,
		       'debit', posted.total - ?::numeric,
		       'adjustment', 'operator_adjustment', ?, 'tron-treasury-test', now(), now()
		  FROM ledger_accounts AS account
		 CROSS JOIN LATERAL (
		       SELECT sum(CASE WHEN direction = 'credit' THEN amount ELSE -amount END) AS total
		         FROM ledger_postings WHERE ledger_account_id = account.id) AS posted
		 WHERE account.chain_asset_id = ?`, amount, auditID, assetID)
}

// Unclaimed and named as waiting for treasury funds, as the merchant API and the console read it.
func (f adoptionFixture) assertWaiting(t *testing.T, withdrawalID uuid.UUID) {
	t.Helper()
	if got, want := f.text(t, `
		SELECT status || '/' || attempt_count || '/' ||
		       CASE WHEN `+sqlfrag.TreasuryShort("w")+` THEN 'treasury_short' ELSE COALESCE(last_error, '-') END || '/' ||
		       (SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = w.id) || '/' ||
		       (SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = w.id)
		  FROM withdrawals AS w WHERE id = ?`, withdrawalID),
		"queued/0/treasury_short/0/0"; got != want {
		t.Fatalf("status/attempts/wait/intents/holds = %s, want %s", got, want)
	}
}

// Whether the merchant API and the console read the payout as waiting for treasury funds from its asset's headroom.
func (f adoptionFixture) short(t *testing.T, withdrawalID uuid.UUID) bool {
	t.Helper()
	return f.scalar(t, `SELECT count(*) FROM withdrawals AS w WHERE w.id = ? AND `+sqlfrag.TreasuryShort("w"),
		withdrawalID) == 1
}

func (f adoptionFixture) assertPaid(t *testing.T, withdrawalID uuid.UUID, node *treasuryNode) {
	t.Helper()
	if got := f.text(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
		withdrawalID); got != "broadcast/1" {
		t.Fatalf("status/attempts once fundable = %s, want broadcast/1", got)
	}
	if node.sent != 1 {
		t.Fatalf("sent %d times once fundable, want 1", node.sent)
	}
}

// Waits while one unit short, pays at exactly enough: the bound is inclusive.
func (f adoptionFixture) waitsThenPays(
	t *testing.T, withdrawalID uuid.UUID, node *treasuryNode, fund func(),
) {
	t.Helper()
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		f.cycle(t, worker, 3)
		f.assertWaiting(t, withdrawalID)
		if node.sent != 0 {
			t.Fatalf("sent %d times while the treasury could not fund it", node.sent)
		}
		fund()
		f.cycle(t, worker, 1)
	})
	f.assertPaid(t, withdrawalID, node)
}

func TestATRXPayoutTheTreasuryCannotFundWaitsWithoutSpendingAnAttempt(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	// Not due, so unread: it must not be marked as waiting on the treasury.
	token := f.seedTRC20Payout(t)
	f.park(t, token.withdrawalID)
	node := &treasuryNode{trx: nativePayoutSun + treasuryMaximumFeeSun - 1}
	f.waitsThenPays(t, f.withdrawalID, node, func() { node.trx++ })
	if got := f.text(t, `SELECT COALESCE(last_error, '-') FROM withdrawals WHERE id = ?`,
		token.withdrawalID); got != "-" {
		t.Fatalf("a payout whose asset was never read is marked %q", got)
	}
}

func TestATRC20PayoutTheTreasuryCannotFundWaitsWithoutSpendingAnAttempt(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	payout := f.seedTRC20Payout(t)
	f.park(t, f.withdrawalID)
	node := &treasuryNode{trx: plentySun, tokens: tokenPayoutAtomic - 1}
	f.waitsThenPays(t, payout.withdrawalID, node, func() { node.tokens++ })

	// The token read asks the payout's contract about the treasury, never the other way round.
	for _, read := range node.reads {
		if read.holder != f.signer.Address() ||
			(read.contract != "" && read.contract != payout.contract) {
			t.Fatalf("read %+v, want the treasury %s at contract %s",
				read, f.signer.Address(), payout.contract)
		}
	}
	if !strings.Contains(fmtReads(node.reads), payout.contract) {
		t.Fatalf("the token balance was never read: %s", fmtReads(node.reads))
	}
}

// The treasury pays the fee in TRX: the held fee, which covers the call's fee limit and bandwidth.
func TestATRC20PayoutWaitsUntilTheTreasuryCanPayItsFee(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	payout := f.seedTRC20Payout(t)
	f.park(t, f.withdrawalID)
	node := &treasuryNode{trx: treasuryMaximumFeeSun - 1, tokens: tokenPayoutAtomic}
	f.waitsThenPays(t, payout.withdrawalID, node, func() { node.trx++ })
}

func fmtReads(reads []treasuryRead) string {
	var parts []string
	for _, read := range reads {
		parts = append(parts, read.contract+"@"+read.holder)
	}
	return strings.Join(parts, " ")
}

// C2: not held back; claimed and failed on its first attempt with nothing signed.
func TestATronPayoutTheLedgerCannotCoverFailsAtOnceEvenWhenTheTreasuryCannotFundIt(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		seed func(t *testing.T, f adoptionFixture) uuid.UUID
	}{
		{"TRX: one sun short of the amount and the held fee", func(t *testing.T, f adoptionFixture) uuid.UUID {
			f.setLedger(t, f.assetID, "3.599999")
			return f.withdrawalID
		}},
		{"TRC-20: one unit short of the amount", func(t *testing.T, f adoptionFixture) uuid.UUID {
			payout := f.seedTRC20Payout(t)
			f.park(t, f.withdrawalID)
			f.setLedger(t, payout.assetID, "7.499999")
			return payout.withdrawalID
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newAdoptionFixture(t)
			withdrawalID := test.seed(t, f)
			node := &treasuryNode{}
			f.asRuntime(t, node, func(_ *Store, worker *Worker) { f.cycle(t, worker, 1) })
			if got, want := f.text(t, `
				SELECT status || '/' || attempt_count || '/' || COALESCE(failure_code, '-') || '/' ||
				       (SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = w.id)
				  FROM withdrawals AS w WHERE id = ?`, withdrawalID),
				"failed/1/insufficient_balance/0"; got != want {
				t.Fatalf("status/attempts/failure/intents = %s, want %s", got, want)
			}
			if f.signer.signed != 0 {
				t.Fatalf("the key signed %d times for a payout the ledger cannot cover", f.signer.signed)
			}
		})
	}
}

// A ledger that covers the payout exactly is covered: a stricter gate would release it to be signed.
func TestTheTronGateIsNeverStricterThanTheReservation(t *testing.T) {
	t.Parallel()
	t.Run("TRX: amount plus the held fee", func(t *testing.T) {
		f := newAdoptionFixture(t)
		f.setLedger(t, f.assetID, "3.6")
		node := &treasuryNode{}
		f.asRuntime(t, node, func(_ *Store, worker *Worker) { f.cycle(t, worker, 2) })
		f.assertWaiting(t, f.withdrawalID)
	})
	t.Run("TRC-20: the amount, and the held fee in TRX", func(t *testing.T) {
		f := newAdoptionFixture(t)
		payout := f.seedTRC20Payout(t)
		f.park(t, f.withdrawalID)
		f.setLedger(t, payout.assetID, "7.5")
		f.setLedger(t, f.assetID, "1.1")
		node := &treasuryNode{}
		f.asRuntime(t, node, func(_ *Store, worker *Worker) { f.cycle(t, worker, 2) })
		f.assertWaiting(t, payout.withdrawalID)
	})
}

// A claim spends an attempt; a node that cannot answer is not a delivery, so the payout waits unclaimed.
func TestATreasuryTheTronNodeCannotReadWaitsWithoutSpendingAnAttempt(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	// Readable, but its fee is TRX: it waits too, and is not marked as a treasury hold.
	token := f.seedTRC20Payout(t)
	// The ledger cannot cover it, yet nothing is claimed while the treasury is unread.
	uncovered := f.seedPayout(t, f.assetID, "500")
	node := &treasuryNode{trx: plentySun, tokens: plentySun,
		readErr: errors.New("rpc error: code = Unavailable")}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		// More cycles than max_attempts.
		for cycle := range 12 {
			err := worker.ProcessNext(context.Background())
			if err == nil || !strings.Contains(err.Error(), "code = Unavailable") {
				t.Fatalf("cycle %d = %v, want the node's error", cycle, err)
			}
		}
		for _, id := range []uuid.UUID{f.withdrawalID, token.withdrawalID, uncovered} {
			if got := f.text(t, `
				SELECT status || '/' || attempt_count || '/' || lease_fencing_token || '/' ||
				       COALESCE(last_error, '-')
				  FROM withdrawals WHERE id = ?`, id); got != "queued/0/0/-" {
				t.Fatalf("status/attempts/fence/last_error = %s, want queued/0/0/-: nothing may be claimed", got)
			}
		}
		node.readErr = nil
		f.cycle(t, worker, 1)
	})
	f.assertPaid(t, f.withdrawalID, node)
}

// A contract whose balanceOf fails holds back its own payouts, not the TRX ones.
func TestATokenTheTronNodeCannotReadHoldsBackOnlyItsOwnPayouts(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	token := f.seedTRC20Payout(t)
	node := &treasuryNode{trx: plentySun, tokens: plentySun,
		tokenErr: errors.New("Tron constant call failed: REVERT opcode executed")}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		for cycle := range 2 {
			err := worker.ProcessNext(context.Background())
			if err == nil || !strings.Contains(err.Error(), "REVERT opcode executed") {
				t.Fatalf("cycle %d = %v, want the token read's error", cycle, err)
			}
		}
	})
	f.assertPaid(t, f.withdrawalID, node)
	if got := f.text(t, `
		SELECT status || '/' || attempt_count || '/' || COALESCE(last_error, '-')
		  FROM withdrawals WHERE id = ?`, token.withdrawalID); got != "queued/0/-" {
		t.Fatalf("the unread token's payout is %s, want queued/0/- (unclaimed, not marked)", got)
	}
}

func TestAnIdleTronCycleAsksTheNodeNothing(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	f.park(t, f.withdrawalID)
	node := &treasuryNode{trx: plentySun}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) { f.cycle(t, worker, 1) })
	if len(node.reads) != 0 {
		t.Fatalf("an idle cycle read the treasury %d times", len(node.reads))
	}
}

// The balance still shows what another payout will spend: its holds come off the headroom.
func TestTwoTronPayoutsThatFitAloneButNotTogetherAreNeverBothSigned(t *testing.T) {
	f := newAdoptionFixture(t)
	second := f.seedPayout(t, f.assetID, "2.5")
	const oneFits = nativePayoutSun + treasuryMaximumFeeSun
	node := &treasuryNode{trx: 2*oneFits - 1}
	f.asRuntime(t, node, func(store *Store, worker *Worker) {
		f.cycle(t, worker, 2)
		if got := f.text(t, `SELECT status FROM withdrawals WHERE id = ?`, f.withdrawalID); got != "broadcast" {
			t.Fatalf("the first payout is %s, want broadcast", got)
		}
		f.assertWaiting(t, second)

		// The fence: a replica whose gate raced the first signing claims it anyway.
		execution, err := store.Claim(context.Background(), "other-replica", f.networks(), time.Minute)
		if err != nil {
			t.Fatalf("claim ungated: %v", err)
		}
		if execution.Lease.WithdrawalID != second {
			t.Fatalf("claimed %s, want the waiting payout %s", execution.Lease.WithdrawalID, second)
		}
		reference := make([]byte, 32)
		_, err = store.PrepareSignedTransaction(context.Background(), execution.Lease, f.signer,
			SigningRequest{
				Reference: ReferenceBlock{Number: 7, ID: reference}, ExpirationAfter: time.Minute,
				MaximumFeeSun: big.NewInt(treasuryMaximumFeeSun), FeeLimitSun: treasuryFeeLimitSun,
				ProviderID: "tron-node",
				Treasury: &TreasuryReading{Balances: map[uuid.UUID]*big.Int{
					f.assetID: big.NewInt(2*oneFits - 1),
				}},
			})
		if !errors.Is(err, ErrTreasuryUnderfunded) {
			t.Fatalf("prepare = %v, want ErrTreasuryUnderfunded", err)
		}
	})
	if got := f.scalar(t, `SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = ?`,
		second); got != 0 {
		t.Fatalf("the refused payout has %d signed intents, want 0", got)
	}
	if node.sent != 1 {
		t.Fatalf("sent %d times, want only the first payout", node.sent)
	}
}

func (f adoptionFixture) assertRaced(t *testing.T, when string) {
	t.Helper()
	if got, want := f.text(t, `
		SELECT status || '/' || attempt_count || '/' || COALESCE(last_error, '-') || '/' ||
		       (SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = w.id)
		  FROM withdrawals AS w WHERE id = ?`, f.withdrawalID),
		"queued/0/"+treasuryHeldBackCode+"/0"; got != want {
		t.Fatalf("the raced payout once %s is %s, want %s", when, got, want)
	}
}

type racingNode struct {
	treasuryNode
	race func()
}

func (n *racingNode) NowBlock(ctx context.Context) (*api.BlockExtention, error) {
	if race := n.race; race != nil {
		n.race = nil
		race()
	}
	return n.treasuryNode.NowBlock(ctx)
}

// The race the fence is for: another replica signs between this worker's gate and its signing. Contention, so the
// claim goes back with its attempt refunded and the cycle does not fail.
func TestAPayoutWhoseGateRacedAnotherReplicaIsReleasedByTheFence(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	second := f.seedPayout(t, f.assetID, "2.5")
	const oneFits = nativePayoutSun + treasuryMaximumFeeSun
	node := &racingNode{trx: 2*oneFits - 1}
	replicaNode := &treasuryNode{trx: 2*oneFits - 1}
	var err error
	f.asRuntime(t, node, func(store *Store, worker *Worker) {
		replica := f.treasuryWorkerAs(t, store, replicaNode, "tron-replica")
		node.race = func() {
			if err := replica.ProcessNext(context.Background()); err != nil {
				t.Errorf("the replica's cycle: %v", err)
			}
		}
		err = worker.ProcessNext(context.Background())
		if err != nil {
			t.Fatalf("the raced cycle = %v, want the claim deferred without failing the cycle", err)
		}
		// Named by the deferral itself: until its retry is due no idle cycle marks it.
		f.assertRaced(t, "released")
		// The next gate sees the replica's holds: it waits without another attempt.
		f.cycle(t, worker, 1)
	})
	f.assertRaced(t, "held back")
	if got := f.text(t, `SELECT status FROM withdrawals WHERE id = ?`, second); got != "broadcast" {
		t.Fatalf("the replica's payout is %s, want broadcast", got)
	}
	if node.sent != 0 || replicaNode.sent != 1 {
		t.Fatalf("sent %d here and %d by the replica, want 0 and 1", node.sent, replicaNode.sent)
	}
}

// Ten races lost in a row, as a real runtime login: the payout never runs out of attempts.
func TestTenLostTreasuryRacesSpendNoAttempt(t *testing.T) {
	f := newAdoptionFixture(t)
	ctx := context.Background()
	store := f.runtimeLogin(t)
	var destination string
	if err := f.db.Raw(`SELECT destination_address FROM withdrawals WHERE id = ?`, f.withdrawalID).
		Scan(&destination).Error; err != nil {
		t.Fatal(err)
	}
	const perPayout = nativePayoutSun + treasuryMaximumFeeSun
	for round := 1; round <= 10; round++ {
		// Older than the fixture's payout, so replica A's claim takes it.
		competitor := uuid.New()
		mustExec(t, f.db, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, amount,
				destination_type, destination_address, fee_policy, status, next_attempt_at, requested_by,
				created_at, updated_at, external_id
			) VALUES (?, ?, ?, 2.5, 'address', ?, 'normal', 'queued', now(),
				'tron-treasury-test', now() - make_interval(mins => ?), now() - make_interval(mins => ?), gen_random_uuid()::text)`,
			competitor, f.blockchainID, f.assetID, destination, 60-round, 60-round)
		// The earlier rounds' competitors hold theirs; this reading funds one more payout, never two.
		reading := int64(perPayout*(round-1) + 5_000_000)
		treasury := TreasuryReading{Balances: map[uuid.UUID]*big.Int{f.assetID: big.NewInt(reading)}}
		replicaA, err := store.claimFundable(ctx, "replica-a", f.networks(), 2*time.Minute, treasury,
			big.NewInt(treasuryMaximumFeeSun))
		if err != nil || replicaA.Lease.WithdrawalID != competitor {
			t.Fatalf("round %d: replica A claimed %+v, %v; want the competitor", round, replicaA, err)
		}
		node := &racingNode{trx: reading}
		node.race = func() {
			if _, err := store.PrepareSignedTransaction(ctx, replicaA.Lease, f.signer, SigningRequest{
				Reference: ReferenceBlock{Number: 7, ID: make([]byte, 32)}, ExpirationAfter: time.Minute,
				MaximumFeeSun: big.NewInt(treasuryMaximumFeeSun), FeeLimitSun: treasuryFeeLimitSun,
				ProviderID: "tron-node", Treasury: &treasury,
			}); err != nil {
				t.Fatalf("round %d: replica A's signing: %v", round, err)
			}
		}
		if err := f.treasuryWorkerAs(t, store, node, "replica-b").ProcessNext(ctx); err != nil {
			t.Fatalf("round %d: replica B's cycle = %v, want the lost race deferred", round, err)
		}
		f.assertRaced(t, fmt.Sprintf("lost race %d", round))
		if node.sent != 0 {
			t.Fatalf("round %d: replica B sent %d times", round, node.sent)
		}
	}
	reaper, err := withdrawalreaper.NewStore(store.db)
	if err != nil {
		t.Fatal(err)
	}
	if reaped, err := reaper.FailExhausted(ctx, f.networks(), 50); err != nil || reaped != 0 {
		t.Fatalf("the reaper closed %d payouts (%v), want none", reaped, err)
	}
	f.assertRaced(t, "the reaper ran")
}

// A token sweep's gas top-up leaves the treasury: its fee hold comes off the headroom.
func TestATronTopUpsFeeHoldComesOffTheTreasuryHeadroom(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	const topUpFee = 7_000_000
	f.holdTopUpFee(t, topUpFee)
	node := &treasuryNode{trx: nativePayoutSun + treasuryMaximumFeeSun + topUpFee - 1}
	f.waitsThenPays(t, f.withdrawalID, node, func() { node.trx++ })
}

// A gas top-up of this network in flight from the treasury to a deposit address, holding a network fee.
func (f adoptionFixture) holdTopUpFee(t *testing.T, sun int64) {
	t.Helper()
	wallet := testutil.SeedDepositWallet(t, f.db, f.blockchainID, "tron-top-up-target")
	topUp := uuid.New()
	testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, kind, amount, destination_type,
				destination_address, fee_policy, status, next_attempt_at, tx_hash, broadcast_at, requested_by)
			SELECT ?, wallet.blockchain_id, ?, 'gas_top_up', 1, 'address', wallet.address, 'normal',
			       'broadcast', NULL, repeat('e', 64), now(), 'tron-top-up-test'
			  FROM deposit_wallets AS wallet WHERE wallet.id = ?`, topUp, f.assetID, wallet)
	})
	f.holdNetworkFee(t, topUp, sun)
}

// A sweep's fee hold is its deposit address's to pay: it never comes off the treasury's headroom.
func TestATronSweepsFeeHoldLeavesTheTreasuryHeadroomAlone(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	f.holdDepositFee(t, 7_000_000)
	node := &treasuryNode{trx: nativePayoutSun + treasuryMaximumFeeSun}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) { f.cycle(t, worker, 1) })
	f.assertPaid(t, f.withdrawalID, node)
}

// A sweep of this network in flight, holding a network fee: the rows the planner and the sweep lane will write.
func (f adoptionFixture) holdDepositFee(t *testing.T, sun int64) {
	t.Helper()
	wallet := testutil.SeedDepositWallet(t, f.db, f.blockchainID, "tron-sweep-holder")
	sweep := uuid.New()
	testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, kind, source_wallet_id, source_address,
				max_fee_atomic, amount, destination_type, destination_address, fee_policy, status,
				next_attempt_at, tx_hash, broadcast_at, requested_by)
			SELECT ?, wallet.blockchain_id, ?, 'sweep', wallet.id, wallet.address, ?, 1, 'address',
			       signer.main_address, 'normal', 'broadcast', NULL, repeat('d', 64), now(), 'tron-sweep-test'
			  FROM deposit_wallets AS wallet
			  JOIN chain_signer_bindings AS signer ON signer.blockchain_id = wallet.blockchain_id
			 WHERE wallet.id = ?`, sweep, f.assetID, sun, wallet)
	})
	f.holdNetworkFee(t, sweep, sun)
}

// The withdrawal's active network fee hold of sun on the native account.
func (f adoptionFixture) holdNetworkFee(t *testing.T, withdrawalID uuid.UUID, sun int64) {
	t.Helper()
	amount := decimal.NewFromInt(sun).Shift(-6).String()
	testutil.WithTriggersDisabled(t, f.db, "withdrawal_reservations", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO withdrawal_reservations (
				id, withdrawal_id, ledger_account_id, blockchain_id, chain_asset_id, purpose, generation,
				amount, status, withdrawal_fencing_token, reservation_token, reserved_by)
			SELECT gen_random_uuid(), ?, account.id, account.blockchain_id, account.chain_asset_id, 'network_fee', 1,
			       ?::numeric, 'active', 1, gen_random_uuid(), 'tron-sweep-test'
			  FROM ledger_accounts AS account WHERE account.blockchain_id = ? AND account.chain_asset_id = ?`,
			withdrawalID, amount, f.blockchainID, f.assetID)
	})
}

// Held back is not head of line: a younger payout the treasury can fund goes first.
func TestAPayoutTheTronTreasuryCannotFundDoesNotBlockOneItCan(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	small := f.seedPayout(t, f.assetID, "0.5")
	// 0.5 TRX and its fee fit; the older 2.5 TRX and its fee do not.
	node := &treasuryNode{trx: 3_000_000}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) { f.cycle(t, worker, 2) })
	f.assertWaiting(t, f.withdrawalID)
	if got := f.text(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`,
		small); got != "broadcast/1" {
		t.Fatalf("the younger payout is %s, want broadcast/1", got)
	}
}

const payoutRow = `
	SELECT status || '/' || attempt_count || '/' || COALESCE(failure_code, '-') || '/' ||
	       COALESCE(last_error, '-') || '/' ||
	       (SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = w.id AND status = 'active')
	  FROM withdrawals AS w WHERE id = ?`

// The reservation guard reads the checkpoint again after the claim's gate: a scanner fallen behind since is
// back-pressure, so the claim goes back with its attempt refunded and the payout pays once the guard admits it.
func TestATronPayoutTheReservationGuardRefusesAfterItsClaimSpendsNoAttempt(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	stop := testutil.FallBehindAtReservation(t, f.db)
	node := &treasuryNode{trx: plentySun}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		for cycle := range 3 {
			// The deferral reports the refusal; the row is what must say it waits.
			_ = worker.ProcessNext(context.Background())
			if got := f.text(t, payoutRow, f.withdrawalID); got != "queued/0/-/canonical_checkpoint_unavailable/0" {
				t.Fatalf("cycle %d = %s, want queued/0/-/canonical_checkpoint_unavailable/0", cycle, got)
			}
		}
		stop()
		f.cycle(t, worker, 1)
	})
	f.assertPaid(t, f.withdrawalID, node)
}

// The overview's payable holds back what this gate does: the held fee, for a token payout too.
func TestThePayoutCeilingIsTheHeldFeeForATokenPayoutToo(t *testing.T) {
	t.Parallel()
	networkID := uuid.New()
	ceilings := (&Worker{config: WorkerConfig{
		NetworkIDs: []uuid.UUID{networkID}, MaximumFeeSun: big.NewInt(15_400_000), FeeLimitSun: 15_000_000,
	}}).PayoutCeilings()
	ceiling, ok := ceilings[networkID]
	if !ok || len(ceilings) != 1 || ceiling.Fee.String() != "15400000" || ceiling.TokenFee.String() != "15400000" ||
		ceiling.LedgerFee.String() != "15400000" || ceiling.Floor != nil {
		t.Fatalf("ceilings = %+v, want the held fee for both kinds and on the ledger", ceilings)
	}
	if (*Worker)(nil).PayoutCeilings() != nil {
		t.Fatal("a network without the lane has a ceiling")
	}
}
