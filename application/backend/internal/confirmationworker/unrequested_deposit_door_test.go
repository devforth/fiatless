package confirmationworker

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	chainevm "fiatless/internal/chainsync/evm"
	"fiatless/internal/ops"
	"fiatless/internal/testutil"

	"gorm.io/gorm"
)

// The runbook's way out of asset_not_depositable, from the terminal: enable-asset refuses an active asset, so the
// deposit door turns its deposits on, audited, and the accept then credits the customer once.
func TestAnArrivalOfAnActiveAssetWithDepositsOffIsAcceptedOnceTheDepositDoorTurnsThemOn(t *testing.T) {
	t.Parallel()
	for _, network := range []struct{ name, reference string }{{"ethereum", "11155111"}, {"bsc", "97"}} {
		t.Run(network.name, func(t *testing.T) {
			f := seedUnrequestedOn(t, network.reference)
			// Enabled for payouts alone, as enable-asset -withdraw leaves a token.
			mustExec(t, f.db, `UPDATE chain_asset_states SET deposit_enabled = false WHERE chain_asset_id = ?`, f.token)
			f.confirmPayment(t, f.payAt(t, 100, f.stranger, []chainevm.LogObservation{
				erc20TransferLog(4, f.contract, f.stranger, f.customerC, 7_000_000)}, nil))
			incident := f.incident(t, f.depositC, f.token, "open")
			run := func(args ...string) (string, error) {
				var out strings.Builder
				var err error
				testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
					err = ops.Run(t.Context(), runtime, ops.Dependencies{}, &out, args)
				})
				return out.String(), err
			}
			accept := []string{"resolve-arrival", "-incident", incident.String(), "-amount", "7",
				"-review", arrivalReview(t, f.db, incident), "-as", "accept", "-operator", "operator:alice",
				"-reason", "the customer paid the token"}
			_, err := run(accept...)
			requireArrivalRefusal(t, err, ops.ArrivalNotDepositable)
			_, err = run("enable-asset", "-network", f.blockchainID.String(), "-asset", f.token.String(), "-deposit",
				"-verified-by", "explorer", "-operator", "operator:alice", "-reason", "take deposits of it")
			if !errors.Is(err, ops.ErrAssetAlreadyActive) {
				t.Fatalf("enable-asset on the active token: %v, want ErrAssetAlreadyActive", err)
			}

			door := []string{"enable-asset-deposit", "-asset", f.token.String(), "-operator", "operator:alice",
				"-reason", "the merchant takes it now"}
			out, err := run(door...)
			if err != nil || !strings.HasPrefix(out, "turned deposits on for asset "+f.token.String()) {
				t.Fatalf("enable-asset-deposit printed %q, %v", out, err)
			}
			if got := f.scalar(t, `SELECT state || ' deposit=' || deposit_enabled || ' withdraw=' || withdraw_enabled
			                         FROM chain_asset_states WHERE chain_asset_id = ?`, f.token); got !=
				"active deposit=true withdraw=true" {
				t.Fatalf("the token is %q after the door, want active with deposits on and payouts kept", got)
			}
			audit := `SELECT string_agg(actor_id || ' | ' || (metadata ->> 'reason') || ' | ' ||
			                            (before_state ->> 'deposit_enabled') || '>' ||
			                            (after_state ->> 'deposit_enabled'), ', ')
			            FROM audit_events WHERE action = 'chain_asset.enable_deposit' AND target_id = ?`
			const audited = "cli:operator:alice | the merchant takes it now | false>true"
			if got := f.scalar(t, audit, f.token.String()); got != audited {
				t.Fatalf("the door's audit is %q, want %q", got, audited)
			}
			if out, err := run(door...); err != nil || !strings.Contains(out, "already on; nothing changed") {
				t.Fatalf("a second enable-asset-deposit printed %q, %v; want nothing changed", out, err)
			}
			if got := f.scalar(t, audit, f.token.String()); got != audited {
				t.Fatalf("after a repeat the audit is %q, want only %q", got, audited)
			}

			if out, err = run(accept...); err != nil || !strings.HasPrefix(out, "accepted arrival "+incident.String()) {
				t.Fatalf("resolve-arrival after the door printed %q, %v", out, err)
			}
			f.drain(t, f.block(t, 100))
			f.drain(t, f.block(t, 100))
			if got, want := f.tokenPostings(t), []string{"7 credit"}; !reflect.DeepEqual(got, want) {
				t.Fatalf("token postings = %q, want %q", got, want)
			}
		})
	}
}

// The same way out on Tron: a TRC-20 payment to a TRX-only address, the token enabled for payouts alone.
func TestATronTokenArrivalWithDepositsOffIsAcceptedOnceTheDepositDoorTurnsThemOn(t *testing.T) {
	t.Parallel()
	f := seedTronUnrequested(t)
	mustExec(t, f.db, `UPDATE chain_asset_states SET deposit_enabled = false WHERE chain_asset_id = ?`, f.token)
	f.confirm(t, 100, f.stranger, f.tokenTransfer(f.strangerTopic, f.topics["t2"], 7_500_000))
	_, _, err := f.resolve(t, "t2", ops.ArrivalAccept)
	requireArrivalRefusal(t, err, ops.ArrivalNotDepositable)

	var out strings.Builder
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		err = ops.Run(t.Context(), runtime, ops.Dependencies{}, &out, []string{"enable-asset-deposit", "-asset", f.token.String(),
			"-operator", "operator:alice", "-reason", "the merchant takes USDT"})
	})
	if err != nil || !strings.HasPrefix(out.String(), "turned deposits on for asset "+f.token.String()) {
		t.Fatalf("enable-asset-deposit printed %q, %v", out.String(), err)
	}
	if _, decided, err := f.resolve(t, "t2", ops.ArrivalAccept); err != nil || !decided {
		t.Fatalf("accept after the door: decided %t, %v", decided, err)
	}
	f.drain(t, 100)
	var credited string
	if err := f.db.Raw(`SELECT COALESCE(trim_scale(sum(amount)), 0)::text FROM project_asset_postings
	                    WHERE chain_asset_id = ? AND direction = 'credit'`, f.token).Row().Scan(&credited); err != nil {
		t.Fatal(err)
	}
	if credited != "7.5" {
		t.Fatalf("after the door and the accept the token credited %s, want 7.5", credited)
	}
}
