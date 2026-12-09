package confirmationworker

import (
	"errors"
	"reflect"
	"testing"

	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The console's Deposits switch on the asset, as the api's runtime role runs it, with the row the console writes first.
func turnDepositsOn(t *testing.T, db *gorm.DB, asset uuid.UUID, reason string) (ops.AssetCapabilities, error) {
	t.Helper()
	request := ops.SetAssetCapabilityRequest{ChainAssetID: asset, Capability: ops.CapabilityDeposit, Enabled: true,
		ConsoleDoor: ops.ConsoleDoor{Operator: "operator:console", Reason: reason,
			ConsoleAuditEventID: testutil.ConsoleAuditEvent(t, db, "admin_console.assets.capability", "chain_asset",
				asset.String(), map[string]any{"capability": ops.CapabilityDeposit, "enabled": true, "reason": reason})}}
	var (
		result ops.AssetCapabilities
		err    error
	)
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		result, err = ops.SetAssetCapability(t.Context(), runtime, request)
	})
	return result, err
}

// The runbook's way out of asset_not_depositable: enable refuses an active asset, so the console's Deposits switch
// turns its deposits on, audited, and the accept then credits the customer once.
func TestAnArrivalOfAnActiveAssetWithDepositsOffIsAcceptedOnceTheDepositDoorTurnsThemOn(t *testing.T) {
	t.Parallel()
	for _, network := range []struct{ name, reference string }{{"ethereum", "11155111"}, {"bsc", "97"}} {
		t.Run(network.name, func(t *testing.T) {
			f := seedUnrequestedOn(t, network.reference)
			// Enabled for payouts alone, as Enable without deposits leaves a token.
			mustExec(t, f.db, `UPDATE chain_assets SET deposit_enabled = false WHERE id = ?`, f.token)
			f.confirmPayment(t, f.payAt(t, 100, f.stranger, []chainevm.LogObservation{
				erc20TransferLog(4, f.contract, f.stranger, f.customerC, 7_000_000)}, nil))
			incident := f.incident(t, f.depositC, f.token, "open")
			accept := func() (ops.ResolvedArrival, error) {
				var (
					resolved ops.ResolvedArrival
					err      error
				)
				testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
					resolved, _, err = ops.ResolveArrival(t.Context(), runtime, ops.ResolveArrivalRequest{
						IncidentID: incident, Outcome: ops.ArrivalAccept, ExpectedAmount: "7",
						Review: arrivalReview(t, f.db, incident), Operator: "operator:alice",
						Reason: "the customer paid the token"})
				})
				return resolved, err
			}
			_, err := accept()
			requireArrivalRefusal(t, err, ops.ArrivalNotDepositable)
			if _, err := ops.EnableAsset(t.Context(), f.db, ops.EnableAssetRequest{BlockchainID: f.blockchainID,
				ChainAssetID: f.token, Deposit: true, VerificationSource: "explorer", Operator: "operator:alice",
				Reason: "take deposits of it"}); !errors.Is(err, ops.ErrAssetAlreadyActive) {
				t.Fatalf("enable on the active token: %v, want ErrAssetAlreadyActive", err)
			}

			if result, err := turnDepositsOn(t, f.db, f.token, "the merchant takes it now"); err != nil || !result.Deposit {
				t.Fatalf("deposits on = %+v, %v", result, err)
			}
			if got := f.scalar(t, `SELECT state || ' deposit=' || deposit_enabled || ' withdraw=' || withdraw_enabled
			                         FROM chain_assets WHERE id = ?`, f.token); got !=
				"active deposit=true withdraw=true" {
				t.Fatalf("the token is %q after the door, want active with deposits on and payouts kept", got)
			}
			audit := `SELECT string_agg(actor_id || ' | ' || (metadata ->> 'reason') || ' | ' ||
			                            (before_state ->> 'deposit_enabled') || '>' ||
			                            (after_state ->> 'deposit_enabled'), ', ')
			            FROM audit_events WHERE action = 'chain_asset.capability' AND target_id = ?`
			const audited = "owner@example.test | the merchant takes it now | false>true"
			if got := f.scalar(t, audit, f.token.String()); got != audited {
				t.Fatalf("the door's audit is %q, want %q", got, audited)
			}
			var refusal *ops.DoorRefusal
			if _, err := turnDepositsOn(t, f.db, f.token, "again"); !errors.As(err, &refusal) ||
				refusal.Code != ops.CapabilityUnchanged {
				t.Fatalf("a second deposits on = %v, want the unchanged refusal", err)
			}
			if got := f.scalar(t, audit, f.token.String()); got != audited {
				t.Fatalf("after a repeat the audit is %q, want only %q", got, audited)
			}

			if resolved, err := accept(); err != nil || resolved.Status != "accepted" {
				t.Fatalf("the accept after the door = %+v, %v", resolved, err)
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
	mustExec(t, f.db, `UPDATE chain_assets SET deposit_enabled = false WHERE id = ?`, f.token)
	f.confirm(t, 100, f.stranger, f.tokenTransfer(f.strangerTopic, f.topics["t2"], 7_500_000))
	_, _, err := f.resolve(t, "t2", ops.ArrivalAccept)
	requireArrivalRefusal(t, err, ops.ArrivalNotDepositable)

	if result, err := turnDepositsOn(t, f.db, f.token, "the merchant takes USDT"); err != nil || !result.Deposit {
		t.Fatalf("deposits on = %+v, %v", result, err)
	}
	if _, decided, err := f.resolve(t, "t2", ops.ArrivalAccept); err != nil || !decided {
		t.Fatalf("accept after the door: decided %t, %v", decided, err)
	}
	f.drain(t, 100)
	var credited string
	if err := f.db.Raw(`SELECT COALESCE(trim_scale(sum(amount)), 0)::text FROM ledger_postings
	                    WHERE chain_asset_id = ? AND direction = 'credit'`, f.token).Row().Scan(&credited); err != nil {
		t.Fatal(err)
	}
	if credited != "7.5" {
		t.Fatalf("after the door and the accept the token credited %s, want 7.5", credited)
	}
}
