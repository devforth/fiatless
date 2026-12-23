package tronoutbound

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/quarantine"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"
	keywallet "github.com/devforth/fiatless/application/backend/internal/wallet"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The deposit's key signs the sweep from the deposit to the treasury, for the payout's lifetime, and the row holds its
// fee alone: a native sweep's bandwidth, with no 1.1 TRX activation floor and no principal.
func TestATronNativeSweepIsSignedByItsDepositKeyAndHoldsOnlyItsBandwidth(t *testing.T) {
	t.Parallel()
	f := newSweepFixture(t)
	wallet, deposit := f.depositWallet(t, 1)
	sweep := f.sweep(t, f.db, sweepRow{asset: f.assetID, wallet: wallet, address: deposit, amount: "4.68",
		maxFee: nativeSweepCapSun})
	// The amount and its cap exactly: the bound is inclusive.
	node := &sweepNode{trx: map[string]int64{deposit: 4_680_000 + nativeSweepCapSun}}
	f.sweepCycle(t, node)

	if got, want := f.text(t, sweepState, sweep), "broadcast - - attempts=1 intents=1 holds=network_fee:0.32"; got != want {
		t.Fatalf("the sweep = %q, want %q", got, want)
	}
	if node.sends != 1 {
		t.Fatalf("sent %d times, want once", node.sends)
	}
	signed := f.signed(t, sweep, deposit).Parameters()
	if signed.DestinationAddress != f.signer.Address() || signed.ContractAddress != nil || signed.AmountSun != "4680000" ||
		signed.FeeLimitSun != 0 {
		t.Fatalf("signed %+v, want 4.68 TRX from %s to the treasury %s", signed, deposit, f.signer.Address())
	}
	if got := f.text(t, `SELECT signer_key_reference FROM signed_transaction_intents WHERE withdrawal_id = ?`,
		sweep); got != (outbound.DepositKey{WalletID: wallet}).Reference() {
		t.Fatalf("the intent names the key %q, want the deposit wallet's", got)
	}
	if got := f.text(t, `
		SELECT extract(epoch FROM tron_expiration - signed_at)::text
		  FROM signed_transaction_intents WHERE withdrawal_id = ?`, sweep); got != "60.000000" {
		t.Fatalf("the sweep signed for %s s, want the payout's 60", got)
	}
}

// A row the head no longer covers, or whose cap today's price passes, fails unsigned and uncharged as stale: the planner
// plans the wallet again at today's figures.
func TestATronSweepThatNoLongerFitsItsRowEndsStale(t *testing.T) {
	t.Parallel()
	rise := stubPrices
	rise.BandwidthPerByte++
	dear := stubPrices
	dear.EnergyPerUnit = 10_000
	for name, test := range map[string]struct {
		token  bool
		node   func(deposit string) *sweepNode
		remark string
	}{
		"a native deposit one sun short": {node: func(deposit string) *sweepNode {
			return &sweepNode{trx: map[string]int64{deposit: 4_680_000 + nativeSweepCapSun - 1}}
		}},
		"a native sweep whose bandwidth price rose": {node: func(deposit string) *sweepNode {
			return &sweepNode{trx: map[string]int64{deposit: 50_000_000}, prices: &rise}
		}},
		"a token deposit one unit short": {token: true, node: func(deposit string) *sweepNode {
			return &sweepNode{trx: map[string]int64{deposit: tokenSweepCapSun},
				tokens: map[string]int64{deposit: 4_999_999}}
		}},
		"a token deposit one sun short of its cap": {token: true, node: func(deposit string) *sweepNode {
			return &sweepNode{trx: map[string]int64{deposit: tokenSweepCapSun - 1},
				tokens: map[string]int64{deposit: 5_000_000}}
		}},
		"a token sweep whose energy price rose past its cap": {token: true, node: func(deposit string) *sweepNode {
			return &sweepNode{trx: map[string]int64{deposit: tokenSweepCapSun},
				tokens: map[string]int64{deposit: 5_000_000}, prices: &dear}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newSweepFixture(t)
			wallet, deposit := f.depositWallet(t, 1)
			row := sweepRow{asset: f.assetID, wallet: wallet, address: deposit, amount: "4.68", maxFee: nativeSweepCapSun}
			if test.token {
				row.asset, row.amount, row.maxFee = f.sweepableToken(t).assetID, "5", tokenSweepCapSun
			}
			sweep := f.sweep(t, f.db, row)
			node := test.node(deposit)
			f.sweepCycle(t, node)
			if got, want := f.text(t, sweepState, sweep), "failed sweep_stale sweep_stale attempts=1 intents=0 holds=-"; got != want {
				t.Fatalf("the sweep = %q, want %q", got, want)
			}
			if node.sends != 0 {
				t.Fatalf("a stale sweep was sent %d times", node.sends)
			}
		})
	}
}

// Two legs, in order: the treasury instance pays the gas top-up as a payout, its principal and a fee held for an
// activation; the token sweep waits unclaimed, spending no attempt, until that top-up confirmed with no reorg case
// open on it, then holds only its own fee.
func TestATronTokenSweepWaitsForItsGasTopUpToConfirm(t *testing.T) {
	t.Parallel()
	f := newSweepFixture(t)
	token := f.sweepableToken(t)
	wallet, deposit := f.depositWallet(t, 2)
	topUp, sweep := f.toppedUpSweep(t, token.assetID, wallet, deposit, "2", "5")
	node := &sweepNode{tokens: map[string]int64{deposit: 5_000_000}}
	waiting := "queued - - attempts=0 intents=0 holds=-"
	requireWaiting := func(step string) {
		t.Helper()
		f.sweepCycle(t, node)
		if got := f.text(t, sweepState, sweep); got != waiting {
			t.Fatalf("%s: the sweep = %q, want %q", step, got, waiting)
		}
	}
	requireWaiting("its top-up queued")

	f.asRuntime(t, &treasuryNode{trx: plentySun, held: map[string]int64{deposit: 0}},
		func(_ *Store, worker *Worker) { f.cycle(t, worker, 1) })
	if got, want := f.text(t, sweepState, topUp), "broadcast - - attempts=1 intents=1 holds=network_fee:1.1,principal:2"; got != want {
		t.Fatalf("the top-up = %q, want %q", got, want)
	}
	requireWaiting("its top-up sent")

	f.observeOutcome(t, f.text(t, `SELECT tx_hash FROM signed_transaction_intents WHERE withdrawal_id = ?`, topUp), 0, true)
	f.asRuntime(t, &treasuryNode{trx: plentySun}, func(_ *Store, worker *Worker) {
		if err := worker.SettleNext(context.Background()); err != nil {
			t.Fatalf("settle the top-up: %v", err)
		}
	})
	if got := f.text(t, `SELECT status FROM withdrawals WHERE id = ?`, topUp); got != "confirmed" {
		t.Fatalf("the top-up is %s, want confirmed", got)
	}
	testutil.WithTriggersDisabled(t, f.db, "outbound_canonical_reorg_cases", func(tx *gorm.DB) {
		mustExec(t, tx, `
			INSERT INTO outbound_canonical_reorg_cases (
				id, withdrawal_id, blockchain_id, chain_asset_id, chain_transaction_id, signed_transaction_intent_id,
				generation, status, tx_hash, former_withdrawal_status, former_transaction_state,
				former_inclusion_block_id, former_inclusion_position, former_inclusion_block_hash
			) SELECT gen_random_uuid(), intent.withdrawal_id, intent.blockchain_id, intent.chain_asset_id, landed.id,
			         intent.id, intent.signing_generation, 'open', intent.tx_hash, 'confirmed', 'confirmed',
			         landed.inclusion_block_id, landed.inclusion_position, landed.inclusion_block_hash
			    FROM signed_transaction_intents AS intent
			    JOIN chain_transactions AS landed
			      ON landed.blockchain_id = intent.blockchain_id AND landed.tx_hash = intent.tx_hash
			   WHERE intent.withdrawal_id = ?`, topUp)
	})
	requireWaiting("a reorg case open on its top-up")
	testutil.WithTriggersDisabled(t, f.db, "outbound_canonical_reorg_cases", func(tx *gorm.DB) {
		mustExec(t, tx, `UPDATE outbound_canonical_reorg_cases
			SET status = 'resolved', reappeared_at = clock_timestamp(), resolved_at = clock_timestamp()
			WHERE withdrawal_id = ?`, topUp)
	})

	node.trx = map[string]int64{deposit: tokenSweepCapSun}
	f.sweepCycle(t, node)
	if got, want := f.text(t, sweepState, sweep), "broadcast - - attempts=1 intents=1 holds=network_fee:2"; got != want {
		t.Fatalf("the sweep once its top-up confirmed = %q, want %q", got, want)
	}
	signed := f.signed(t, sweep, deposit).Parameters()
	if signed.DestinationAddress != f.signer.Address() || signed.ContractAddress == nil ||
		*signed.ContractAddress != token.contract || signed.AmountSun != "5000000" {
		t.Fatalf("signed %+v, want 5 tokens of %s to the treasury", signed, token.contract)
	}
	// The token's ceiling at stubEnergy and 100 sun, under the row's cap less 400 bytes of bandwidth.
	if signed.FeeLimitSun != 121_900 {
		t.Fatalf("signed a fee limit of %d sun, want the quote's 121900", signed.FeeLimitSun)
	}
	// The treasury's own transfer is asked first, then the deposit's as a holder and as a new one.
	if want := []string{f.signer.Address(), deposit, deposit}; !slices.Equal(node.senders, want) {
		t.Fatalf("simulated transfers from %v, want %v", node.senders, want)
	}
}

// Its top-up already paid the deposit's gas, so a fee rise past its cap is waited out, unsigned, spending no attempt
// and writing no payout fee-limit hold; it signs once the price is back.
func TestATokenSweepBehindItsTopUpWaitsOutAFeeRiseSpendingNoAttempt(t *testing.T) {
	t.Parallel()
	f := newSweepFixture(t)
	token := f.sweepableToken(t)
	wallet, deposit := f.depositWallet(t, 3)
	topUp, sweep := f.toppedUpSweep(t, token.assetID, wallet, deposit, "2", "5")
	f.asRuntime(t, &treasuryNode{trx: plentySun, held: map[string]int64{deposit: 0}},
		func(_ *Store, worker *Worker) { f.cycle(t, worker, 1) })
	f.observeOutcome(t, f.text(t, `SELECT tx_hash FROM signed_transaction_intents WHERE withdrawal_id = ?`, topUp), 0, true)
	f.asRuntime(t, &treasuryNode{trx: plentySun}, func(_ *Store, worker *Worker) {
		if err := worker.SettleNext(context.Background()); err != nil {
			t.Fatalf("settle the top-up: %v", err)
		}
	})
	dear := stubPrices
	dear.EnergyPerUnit = 10_000
	node := &sweepNode{trx: map[string]int64{deposit: tokenSweepCapSun}, tokens: map[string]int64{deposit: 5_000_000},
		prices: &dear}
	for cycle := range 3 {
		f.sweepCycle(t, node)
		if got, want := f.text(t, sweepState, sweep), "queued - network_fee_above_limit attempts=0 intents=0 holds=-"; got != want {
			t.Fatalf("cycle %d over the cap: the sweep = %q, want %q", cycle, got, want)
		}
	}
	if got := f.scalar(t, `SELECT count(*) FROM outbound_fee_limit_holds WHERE blockchain_id = ?`, f.blockchainID); got != 0 {
		t.Fatalf("a sweep wrote %d payout fee-limit holds", got)
	}
	node.prices = nil
	f.sweepCycle(t, node)
	if got, want := f.text(t, sweepState, sweep), "broadcast - network_fee_above_limit attempts=1 intents=1 holds=network_fee:2"; got != want {
		t.Fatalf("once the price fell the sweep = %q, want %q", got, want)
	}
}

// A refusal at the deposit (its freeze) ends the sweep unsigned and uncharged in its wallet's verdict; one of the
// treasury's own transfer ends it too, under the treasury's name. Neither is ever written as the treasury's refusal,
// which holds the token's payouts: only the treasury's own transfers record it.
func TestAFrozenDepositEndsItsSweepInAVerdictAndNeverInATreasuryRefusal(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		refusedBy     func(f sweepFixture, deposit string) string
		code, verdict string
		senders       int
	}{
		"the deposit's transfer": {
			refusedBy: func(_ sweepFixture, deposit string) string { return deposit },
			code:      treasurycustody.TokenRefusesTransfer, verdict: "token_refused", senders: 2,
		},
		"the treasury's own transfer": {
			refusedBy: func(f sweepFixture, _ string) string { return f.signer.Address() },
			code:      treasurycustody.TokenRefusesTreasury, verdict: "treasury_refuses", senders: 2,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newSweepFixture(t)
			token := f.sweepableToken(t)
			wallet, deposit := f.depositWallet(t, 4)
			sweep := f.sweep(t, f.db, sweepRow{asset: token.assetID, wallet: wallet, address: deposit, amount: "5",
				maxFee: tokenSweepCapSun})
			node := &sweepNode{trx: map[string]int64{deposit: tokenSweepCapSun},
				tokens: map[string]int64{deposit: 5_000_000}, refuses: map[string]bool{test.refusedBy(f, deposit): true}}
			f.sweepCycle(t, node)
			if got, want := f.text(t, sweepState, sweep),
				"failed "+test.code+" "+test.code+" attempts=1 intents=0 holds=-"; got != want {
				t.Fatalf("the refused sweep = %q, want %q", got, want)
			}
			if got := f.text(t, `
				SELECT verdict FROM sweep_verdicts
				 WHERE deposit_wallet_id = ? AND chain_asset_id = ?`, wallet, token.assetID); got != test.verdict {
				t.Fatalf("the wallet's verdict = %q, want %q", got, test.verdict)
			}
			if got := f.scalar(t, `SELECT count(*) FROM treasury_transfer_refusals WHERE blockchain_id = ?`,
				f.blockchainID); got != 0 {
				t.Fatalf("a sweep's refusal wrote %d treasury refusals", got)
			}
			if len(node.senders) != test.senders || node.senders[0] != f.signer.Address() || node.sends != 0 {
				t.Fatalf("simulated %v and sent %d times, want the treasury's own transfer asked first and nothing sent",
					node.senders, node.sends)
			}
		})
	}
}

// The sweep ends with its verdict or not at all: ended without one, the planner would queue it again at once.
func TestARefusedSweepEndsWithItsVerdictOrStaysClaimed(t *testing.T) {
	t.Parallel()
	for name, on := range map[string]string{
		"no verdict today": `BEFORE INSERT ON sweep_verdicts FOR EACH ROW`,
		"no end today":     `BEFORE UPDATE ON withdrawals FOR EACH ROW WHEN (NEW.status = 'failed')`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newSweepFixture(t)
			token := f.sweepableToken(t)
			wallet, deposit := f.depositWallet(t, 4)
			sweep := f.sweep(t, f.db, sweepRow{asset: token.assetID, wallet: wallet, address: deposit, amount: "5",
				maxFee: tokenSweepCapSun})
			mustExec(t, f.db, `
				CREATE FUNCTION refuse_today() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN RAISE EXCEPTION '`+name+`'; END $$`)
			mustExec(t, f.db, `CREATE TRIGGER aa_refuse_today `+on+` EXECUTE FUNCTION refuse_today()`)
			node := &sweepNode{trx: map[string]int64{deposit: tokenSweepCapSun},
				tokens: map[string]int64{deposit: 5_000_000}, refuses: map[string]bool{deposit: true}}
			f.sweepAsRuntime(t, node, func(worker *SweepWorker) {
				if err := worker.ProcessNext(context.Background()); err == nil || !strings.Contains(err.Error(), name) {
					t.Fatalf("a refused sweep with %s = %v, want that error", name, err)
				}
			})
			if got, want := f.text(t, sweepState, sweep), "signing - - attempts=1 intents=0 holds=-"; got != want {
				t.Fatalf("the refused sweep = %q, want %q", got, want)
			}
			if got := f.text(t, `SELECT count(*)::text FROM sweep_verdicts WHERE deposit_wallet_id = ?`, wallet); got != "0" {
				t.Fatalf("a sweep still claimed left %s verdicts, want none", got)
			}
		})
	}
}

// A refusal the payout lane records while a sweep of the token prices itself stays: a deposit's passing transfer says
// nothing of the treasury's (attack S2). Neither the treasury's refusal nor the payouts' fee-limit hold is lifted, and a
// sweep of a token with a refusal recorded is never claimed.
func TestASweepLeavesTheTreasurysRefusalAndThePayoutsFeeLimitHoldInPlace(t *testing.T) {
	t.Parallel()
	f := newSweepFixture(t)
	token := f.sweepableToken(t)
	wallet, deposit := f.depositWallet(t, 5)
	sweep := f.sweep(t, f.db, sweepRow{asset: token.assetID, wallet: wallet, address: deposit, amount: "5",
		maxFee: tokenSweepCapSun})
	mustExec(t, f.db, `
		INSERT INTO outbound_fee_limit_holds (blockchain_id, chain_asset_id, withdrawal_id, held_until, updated_at)
		VALUES (?, ?, ?, clock_timestamp() + interval '10 minutes', clock_timestamp())`,
		f.blockchainID, token.assetID, token.withdrawalID)
	node := &sweepNode{trx: map[string]int64{deposit: tokenSweepCapSun}, tokens: map[string]int64{deposit: 5_000_000}}
	recorded := false
	node.onSimulate = func() {
		if !recorded {
			recorded = true
			if err := treasurycustody.RecordTransferRefusal(context.Background(), f.db, f.blockchainID, token.assetID,
				true); err != nil {
				t.Errorf("record the payout lane's refusal: %v", err)
			}
		}
	}
	f.sweepCycle(t, node)
	if got, want := f.text(t, sweepState, sweep), "broadcast - - attempts=1 intents=1 holds=network_fee:2"; got != want {
		t.Fatalf("the sweep = %q, want %q", got, want)
	}
	if got := f.scalar(t, `SELECT count(*) FROM treasury_transfer_refusals WHERE chain_asset_id = ?`,
		token.assetID); got != 1 {
		t.Fatal("a sweep's passing simulation lifted the treasury's refusal")
	}
	if got := f.scalar(t, `SELECT count(*) FROM outbound_fee_limit_holds WHERE chain_asset_id = ?`,
		token.assetID); got != 1 {
		t.Fatal("a sweep's passing fee check lifted the payouts' fee-limit hold")
	}

	// With the refusal recorded, the next sweep of the token waits unclaimed.
	other, otherDeposit := f.depositWallet(t, 6)
	next := f.sweep(t, f.db, sweepRow{asset: token.assetID, wallet: other, address: otherDeposit, amount: "5",
		maxFee: tokenSweepCapSun})
	f.sweepCycle(t, &sweepNode{trx: map[string]int64{otherDeposit: tokenSweepCapSun},
		tokens: map[string]int64{otherDeposit: 5_000_000}})
	if got, want := f.text(t, sweepState, next), "queued - - attempts=0 intents=0 holds=-"; got != want {
		t.Fatalf("a sweep of a token the treasury cannot send = %q, want %q", got, want)
	}
}

// Expiry ends a holds-only sweep's send only past the node's absence proof and Tronscan's: while Tronscan holds the send
// nothing signs again, and the treasury instance's recovery never ends a sweep. Then it is signed once more.
func TestATronSweepIsSentOnceUntilTronscanAgreesItsSendIsAbsent(t *testing.T) {
	f := newSweepFixture(t)
	wallet, deposit := f.depositWallet(t, 7)
	sweep := f.sweep(t, f.db, sweepRow{asset: f.assetID, wallet: wallet, address: deposit, amount: "4.68",
		maxFee: nativeSweepCapSun})
	node := &sweepNode{trx: map[string]int64{deposit: 50_000_000}, sendErr: errors.New("connection reset")}
	window := 2 * time.Second
	held := f.sweepWorker(t, f.store, node, holdingTronscan{}, window)
	if err := held.ProcessNext(context.Background()); err != nil {
		t.Fatalf("the unanswered send: %v", err)
	}
	signing := "signing - - attempts=1 intents=1 holds=network_fee:0.32"
	if got := f.text(t, sweepState, sweep); got != signing {
		t.Fatalf("after the unanswered send the sweep = %q, want %q", got, signing)
	}
	var expiration, lease time.Time
	if err := f.db.Raw(`SELECT tron_expiration FROM signed_transaction_intents WHERE withdrawal_id = ?`, sweep).
		Scan(&expiration).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Raw(`SELECT lease_expires_at FROM withdrawals WHERE id = ?`, sweep).Scan(&lease).Error; err != nil {
		t.Fatal(err)
	}
	if lease.After(expiration) {
		expiration = lease
	}
	f.waitForExpiry(t, expiration)

	for name, recover := range map[string]func(context.Context) error{
		"Tronscan holds the send":                        held.RecoverExpired,
		"the treasury instance with Tronscan agreeing":   f.workerAsking(t, agreeingTronscan{}).RecoverExpired,
		"a cycle of the sweep instance while it is held": held.ProcessNext,
	} {
		if err := recover(context.Background()); err != nil && !errors.Is(err, ErrStillLive) {
			t.Fatalf("%s: %v", name, err)
		}
		if got := f.text(t, sweepState, sweep); got != signing {
			t.Fatalf("%s: the sweep = %q, want still %q", name, got, signing)
		}
	}

	agreed := f.sweepWorker(t, f.store, node, agreeingTronscan{}, window)
	if err := agreed.RecoverExpired(context.Background()); err != nil {
		t.Fatalf("recover once Tronscan agrees: %v", err)
	}
	if got, want := f.text(t, sweepState, sweep), "queued - expired_without_inclusion attempts=1 intents=1 holds=-"; got != want {
		t.Fatalf("once proven absent the sweep = %q, want %q", got, want)
	}
	node.sendErr = nil
	if err := agreed.ProcessNext(context.Background()); err != nil {
		t.Fatalf("the next claim: %v", err)
	}
	if got, want := f.text(t, sweepState, sweep),
		"broadcast - expired_without_inclusion attempts=2 intents=2 holds=network_fee:0.32"; got != want {
		t.Fatalf("signed again the sweep = %q, want %q", got, want)
	}
	if node.sends != 2 {
		t.Fatalf("sent %d times, want twice: once per proven-absent signing", node.sends)
	}
}

// Tronscan holds every send the node shows absent.
type holdingTronscan struct{}

func (holdingTronscan) ConfirmAbsent(context.Context, int64, []string) error {
	return ErrTronscanHoldsTheSend
}

// The ledger's native account must hold the sweep's fee: short of it the sweep waits unclaimed, spending no attempt.
func TestATronSweepWaitsUnclaimedUntilTheLedgerCanHoldItsFee(t *testing.T) {
	t.Parallel()
	f := newSweepFixture(t)
	wallet, deposit := f.depositWallet(t, 8)
	sweep := f.sweep(t, f.db, sweepRow{asset: f.assetID, wallet: wallet, address: deposit, amount: "4.68",
		maxFee: nativeSweepCapSun})
	f.setLedger(t, f.assetID, "0.319999")
	node := &sweepNode{trx: map[string]int64{deposit: 50_000_000}}
	f.sweepCycle(t, node)
	if got, want := f.text(t, sweepState, sweep), "queued - - attempts=0 intents=0 holds=-"; got != want {
		t.Fatalf("a sweep the ledger cannot hold = %q, want %q", got, want)
	}
	f.credit(t, f.assetID, "0.000001")
	f.sweepCycle(t, node)
	if got, want := f.text(t, sweepState, sweep), "broadcast - - attempts=1 intents=1 holds=network_fee:0.32"; got != want {
		t.Fatalf("once the ledger holds the fee the sweep = %q, want %q", got, want)
	}
}

// A deposit key that derives another address than the one recorded signs nothing: the sweep fails
// unsigned and its wallet's asset is set aside at once.
func TestADepositKeyThatDerivesAnotherAddressSignsNothing(t *testing.T) {
	t.Parallel()
	f := newSweepFixture(t)
	// Index 9's address, recorded at index 10's path.
	deposit := f.addressAt(t, 9)
	wallet, _ := f.recordWallet(t, 10, f.generator.GetDerivationPath(195, 0, 0, 10), deposit)
	sweep := f.sweep(t, f.db, sweepRow{asset: f.assetID, wallet: wallet, address: deposit, amount: "4.68",
		maxFee: nativeSweepCapSun})
	node := &sweepNode{trx: map[string]int64{deposit: 50_000_000}}
	f.sweepCycle(t, node)
	if got, want := f.text(t, sweepState, sweep),
		"failed deposit_key_mismatch deposit_key_mismatch attempts=1 intents=0 holds=-"; got != want {
		t.Fatalf("the sweep = %q, want %q", got, want)
	}
	// The planner clears a counting run each time it plans the wallet again, so only a set-aside outlasts it.
	if err := quarantine.Clear(f.db, quarantine.SweepItem, &f.assetID, wallet); err != nil {
		t.Fatal(err)
	}
	if got := f.text(t, `
		SELECT lane || ' ' || failure_code || ' ' || consecutive_failures || ' ' ||
		       CASE WHEN quarantined_at IS NULL THEN 'counting' ELSE 'operator_attention' END FROM lane_item_quarantine
		 WHERE item_id = ? AND chain_asset_id = ?`, wallet, f.assetID); got !=
		"sweep_item deposit_key_mismatch 1 operator_attention" {
		t.Fatalf("the wallet's asset = %q, want set aside at once for deposit_key_mismatch", got)
	}
	if node.sends != 0 {
		t.Fatalf("sent %d times", node.sends)
	}
}

// The treasury instance never claims a sweep, reads the treasury for one, or marks one as waiting on the treasury.
func TestTheTreasuryInstanceLeavesSweepsToTheirOwnInstance(t *testing.T) {
	t.Parallel()
	f := newSweepFixture(t)
	wallet, deposit := f.depositWallet(t, 11)
	sweep := f.sweep(t, f.db, sweepRow{asset: f.assetID, wallet: wallet, address: deposit, amount: "4.68",
		maxFee: nativeSweepCapSun})
	node := &treasuryNode{trx: 1}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) { f.cycle(t, worker, 2) })
	if got, want := f.text(t, sweepState, sweep), "queued - - attempts=0 intents=0 holds=-"; got != want {
		t.Fatalf("the sweep after the treasury's cycles = %q, want %q", got, want)
	}
	if len(node.reads) != 0 {
		t.Fatalf("the treasury was read %d times for a sweep alone", len(node.reads))
	}
	// Due beside a payout the treasury cannot fund, the sweep is never marked as waiting on it.
	mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`, f.withdrawalID)
	f.asRuntime(t, node, func(_ *Store, worker *Worker) { f.cycle(t, worker, 1) })
	f.assertWaiting(t, f.withdrawalID)
	if got, want := f.text(t, sweepState, sweep), "queued - - attempts=0 intents=0 holds=-"; got != want ||
		f.short(t, sweep) {
		t.Fatalf("the sweep beside a held-back payout = %q (named %v), want %q and never named", got,
			f.short(t, sweep), want)
	}
}

func TestNewSweepWorkerRefusesUnsafeConfiguration(t *testing.T) {
	t.Parallel()
	keys, err := NewDepositKeys(keywallet.NewBIP44KeyGenerator(depositKeysTestMnemonic, ""))
	if err != nil {
		t.Fatal(err)
	}
	valid := WorkerConfig{
		Owner: "tron-sweep", NetworkIDs: []uuid.UUID{uuid.New()}, LeaseDuration: 2 * time.Minute,
		ExpirationWindow: time.Minute, ProviderID: "tron-node", Absence: agreeingTronscan{},
	}
	store := &Store{lane: &outbound.Store{}}
	for name, mutate := range map[string]func(*WorkerConfig){
		"no owner":                      func(c *WorkerConfig) { c.Owner = " " },
		"no provider":                   func(c *WorkerConfig) { c.ProviderID = "" },
		"no Tronscan witness":           func(c *WorkerConfig) { c.Absence = nil },
		"no network":                    func(c *WorkerConfig) { c.NetworkIDs = nil },
		"a window as long as the lease": func(c *WorkerConfig) { c.ExpirationWindow = c.LeaseDuration },
		"a window past the protocol's": func(c *WorkerConfig) {
			c.LeaseDuration, c.ExpirationWindow = 48*time.Hour, 25*time.Hour
		},
		"a negative fee limit": func(c *WorkerConfig) { c.FeeLimitSun = -1 },
		"a negative retry":     func(c *WorkerConfig) { c.RetryDelay = -time.Second },
	} {
		config := valid
		mutate(&config)
		if _, err := NewSweepWorker(store, stubNode{}, keys, config); !errors.Is(err, ErrInvalidWorker) {
			t.Fatalf("%s: NewSweepWorker() error = %v, want ErrInvalidWorker", name, err)
		}
	}
	if _, err := NewSweepWorker(store, stubNode{}, nil, valid); !errors.Is(err, ErrInvalidWorker) {
		t.Fatalf("no deposit keys: NewSweepWorker() error = %v, want ErrInvalidWorker", err)
	}
	worker, err := NewSweepWorker(store, stubNode{}, keys, valid)
	if err != nil {
		t.Fatalf("a safe configuration was refused: %v", err)
	}
	// Its loops run beside the payout instance's on one network, under names of their own.
	sweeps, payouts := worker.TaskNames(TaskConfig{}), (&Worker{}).TaskNames(TaskConfig{})
	if len(sweeps) != 3 {
		t.Fatalf("the sweep instance runs %v, want its broadcast, recovery and settlement loops", sweeps)
	}
	for _, name := range sweeps {
		if slices.Contains(payouts, name) || !strings.Contains(name, "tron-sweep") {
			t.Fatalf("the sweep instance's task %q is not its own beside %v", name, payouts)
		}
	}
	if config := (TaskConfig{FeeLimitSun: 7}).SweepWorkerConfig(uuid.New()); config.Owner != SweepOwner ||
		config.ExpirationWindow != ExpirationWindow || config.FeeLimitSun != 7 {
		t.Fatalf("the sweep instance's configuration = %+v, want its owner under the payout's window and fee limit", config)
	}
}

// A restored database, or TRX someone else sent, can leave the deposit already holding what its top-up would bring:
// the top-up's claim reads the deposit at the head, ends unsent as gas_already_there once it holds its sweep's fee
// cap, and the token sweep waiting on it signs. Below the cap the top-up is sent.
func TestATronGasTopUpWhoseDepositHoldsTheGasEndsUnsentAndItsSweepSigns(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name         string
		held         int64
		topUp, sweep string
	}{
		{"the deposit holds the sweep's fee cap", tokenSweepCapSun,
			"failed gas_already_there gas_already_there attempts=1 intents=0 holds=-",
			"broadcast - - attempts=1 intents=1 holds=network_fee:2"},
		{"the deposit holds one sun less", tokenSweepCapSun - 1,
			"broadcast - - attempts=1 intents=1 holds=network_fee:1.1,principal:2",
			"queued - - attempts=0 intents=0 holds=-"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newSweepFixture(t)
			token := f.sweepableToken(t)
			wallet, deposit := f.depositWallet(t, 4)
			topUp, sweep := f.toppedUpSweep(t, token.assetID, wallet, deposit, "2", "5")
			treasury := &treasuryNode{trx: plentySun, held: map[string]int64{deposit: test.held}}
			f.asRuntime(t, treasury, func(_ *Store, worker *Worker) { f.cycle(t, worker, 1) })
			if got := f.text(t, sweepState, topUp); got != test.topUp {
				t.Fatalf("the top-up = %q with %d sent, want %q", got, treasury.sent, test.topUp)
			}
			f.sweepCycle(t, &sweepNode{trx: map[string]int64{deposit: test.held},
				tokens: map[string]int64{deposit: 5_000_000}})
			if got := f.text(t, sweepState, sweep); got != test.sweep {
				t.Fatalf("the token sweep = %q, want %q", got, test.sweep)
			}
		})
	}
}

// The Tron treasury signs with no nonce lane, so a payout behind an older gas
// top-up waits for that top-up's claim alone, never its confirmation. Only the EVM claim, whose treasury admits one
// transaction until it confirms, orders due payouts first.
func TestATronPayoutBehindAnOlderGasTopUpWaitsOnlyForItsClaim(t *testing.T) {
	t.Parallel()
	f := newSweepFixture(t)
	token := f.sweepableToken(t)
	wallet, deposit := f.depositWallet(t, 5)
	topUp, _ := f.toppedUpSweep(t, token.assetID, wallet, deposit, "2", "5")
	payout := f.seedPayout(t, f.assetID, "1")
	f.asRuntime(t, &treasuryNode{trx: plentySun, held: map[string]int64{deposit: 0}},
		func(_ *Store, worker *Worker) { f.cycle(t, worker, 2) })
	for name, id := range map[string]uuid.UUID{"the older top-up": topUp, "the payout behind it": payout} {
		if got := f.text(t, `SELECT status FROM withdrawals WHERE id = ?`, id); got != "broadcast" {
			t.Fatalf("%s is %s after two ticks with nothing confirmed, want broadcast", name, got)
		}
	}
}
