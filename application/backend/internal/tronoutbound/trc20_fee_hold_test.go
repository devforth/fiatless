package tronoutbound

import (
	"context"
	"testing"

	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"github.com/sethvargo/go-envconfig"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// The shipped defaults, as the environment parser applies them.
func shippedTaskConfig(t *testing.T) TaskConfig {
	t.Helper()
	var config TaskConfig
	if err := envconfig.ProcessWith(context.Background(), &envconfig.Config{
		Target: &config, Lookuper: envconfig.MapLookuper(map[string]string{}),
	}); err != nil {
		t.Fatalf("parse the Tron outbound defaults: %v", err)
	}
	return config
}

// Signs and sends the fixture's TRC-20 payout with the shipped defaults, as the runtime role.
func (f adoptionFixture) sendTRC20WithShippedDefaults(t *testing.T) (uuid.UUID, string) {
	t.Helper()
	token := f.seedTRC20Payout(t)
	f.park(t, f.withdrawalID)
	config := shippedTaskConfig(t)
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := NewStore(runtime)
		if err != nil {
			t.Fatal(err)
		}
		worker, err := NewWorker(store, &treasuryNode{trx: plentySun, tokens: plentySun}, f.signer,
			config.WorkerConfig(f.blockchainID))
		if err != nil {
			t.Fatalf("the shipped defaults compose no worker: %v", err)
		}
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("send the TRC-20 payout: %v", err)
		}
	})
	return token.withdrawalID, f.text(t, `SELECT tx_hash FROM signed_transaction_intents WHERE withdrawal_id = ?`,
		token.withdrawalID)
}

func (f adoptionFixture) settleWithShippedDefaults(t *testing.T) {
	t.Helper()
	config := shippedTaskConfig(t)
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := NewStore(runtime)
		if err != nil {
			t.Fatal(err)
		}
		worker, err := NewWorker(store, &treasuryNode{}, f.signer, config.WorkerConfig(f.blockchainID))
		if err != nil {
			t.Fatal(err)
		}
		if err := worker.SettleNext(context.Background()); err != nil {
			t.Fatalf("settle: %v", err)
		}
	})
}

func (f adoptionFixture) payoutFees(t *testing.T, withdrawalID uuid.UUID) (held, posted string) {
	t.Helper()
	return f.text(t, `SELECT trim_scale(amount)::text FROM withdrawal_reservations
			WHERE withdrawal_id = ? AND purpose = 'network_fee'`, withdrawalID),
		f.text(t, `SELECT COALESCE((SELECT trim_scale(amount)::text FROM project_asset_postings
			WHERE withdrawal_id = ? AND role = 'network_fee'), '-')`, withdrawalID)
}

// A USDT transfer to a first-time holder: 13.65 TRX of energy under the fee limit, and 0.345 TRX of bandwidth.
func TestATRC20PayoutChargedWithinItsFeeLimitAndBandwidthSettles(t *testing.T) {
	f := newAdoptionFixture(t)
	withdrawalID, txHash := f.sendTRC20WithShippedDefaults(t)
	const chargedSun = 13_650_000 + 345_000
	f.observeOutcome(t, txHash, chargedSun, true)
	f.settleWithShippedDefaults(t)

	if got := f.text(t, `SELECT status || '/' || (SELECT count(*) FROM withdrawal_reservations
		WHERE withdrawal_id = w.id AND status = 'active') FROM withdrawals AS w WHERE id = ?`,
		withdrawalID); got != "confirmed/0" {
		t.Fatalf("status/active holds = %s, want confirmed/0", got)
	}
	held, posted := f.payoutFees(t, withdrawalID)
	if held != "15.4" || posted != decimal.NewFromInt(chargedSun).Shift(-6).String() {
		t.Fatalf("fee held %s and posted %s, want 15.4 held and the 13.995 charged", held, posted)
	}
}

// OUT_OF_ENERGY burns the whole fee limit and delivers nothing: the worst case, with the largest bandwidth.
func TestATRC20PayoutThatRanOutOfEnergyFailsAndPostsItsWholeFee(t *testing.T) {
	f := newAdoptionFixture(t)
	withdrawalID, txHash := f.sendTRC20WithShippedDefaults(t)
	burnedSun := shippedTaskConfig(t).FeeLimitSun + trc20BandwidthCeilingSun
	f.observeOutcome(t, txHash, burnedSun, false)
	f.settleWithShippedDefaults(t)

	if got := f.text(t, `SELECT status || '/' || COALESCE(failure_code, '-') || '/' ||
		(SELECT count(*) FROM withdrawal_reservations WHERE withdrawal_id = w.id AND status = 'active') || '/' ||
		(SELECT count(*) FROM project_asset_postings WHERE withdrawal_id = w.id AND role = 'principal')
		FROM withdrawals AS w WHERE id = ?`, withdrawalID); got != "failed/protocol_execution_failed/0/0" {
		t.Fatalf("status/failure/active holds/principal postings = %s, want failed/protocol_execution_failed/0/0", got)
	}
	if held, posted := f.payoutFees(t, withdrawalID); held != "15.4" || posted != "15.4" {
		t.Fatalf("fee held %s and posted %s, want the 15.4 burned, all of the hold", held, posted)
	}
}
