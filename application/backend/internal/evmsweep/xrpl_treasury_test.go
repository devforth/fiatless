package evmsweep

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"fiatless/internal/sweeps"
	"fiatless/internal/testutil"
	"fiatless/internal/xrploutbound"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// Retain 98.5 of the 100 XRP credited: the 99,980 drops left to sweep are below a 1 XRP base reserve.
func xrplSubReservePolicies(t *testing.T) PolicySet {
	t.Helper()
	set, err := NewPolicySet([]AssetPolicy{{
		Namespace: XRPLProfile.Namespace, Reference: xrplSweepFixtureReference,
		AssetKey: "native", MinimumSweepAmount: "0.000001", RetainAmount: "98.5",
		ReferenceMaxBlockGap: 30,
	}})
	if err != nil {
		t.Fatalf("build the policy set: %v", err)
	}
	return set
}

// rippled's actNotFound, as XRPLSweepNode wraps it.
func xrplAccountNotFound() error {
	return &XRPLSweepRPCError{cause: fmt.Errorf("%w: actNotFound", xrploutbound.ErrAccountNotFound)}
}

// The wallet's item in the newest session, as status/skip reason, or "" when that session did not enrol it.
func (f *xrplSweepFixture) newestItem(t *testing.T) string {
	t.Helper()
	return f.text(t, `
		SELECT COALESCE((
		    SELECT item.status || COALESCE('/' || item.skip_reason_code, '')
		      FROM evm_sweep_items AS item
		     WHERE item.deposit_wallet_id = ? AND item.session_id = (
		           SELECT id FROM evm_sweep_sessions WHERE blockchain_id = ?
		            ORDER BY created_at DESC, id DESC LIMIT 1)), '')`, f.depositID, f.blockchainID)
}

// A new session, planned, then one reservation tick.
func (f *xrplSweepFixture) nextSession(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	if err := f.worker.QueueSessions(ctx); err != nil {
		t.Fatalf("queue a session: %v", err)
	}
	for pass := 0; pass < 4; pass++ {
		if err := f.worker.PlanNext(ctx); err != nil {
			t.Fatalf("plan: %v", err)
		}
	}
	if err := f.worker.ReserveNext(ctx); err != nil {
		t.Fatalf("reserve: %v", err)
	}
}

func TestAConsolidationTheTreasuryCannotReceiveWaitsUnchargedByName(t *testing.T) {
	t.Parallel()
	for _, refusal := range []struct {
		name, reason string
		policies     func(*testing.T) PolicySet
		answer       func(f *xrplSweepFixture)
	}{
		{"an unfunded treasury and a payment below the base reserve", sweeps.XRPLTreasuryUnfunded, xrplSubReservePolicies,
			func(f *xrplSweepFixture) {
				f.node.accountErrs = map[string]error{f.treasury.address: xrplAccountNotFound()}
			}},
		{"a treasury that requires a destination tag", sweeps.XRPLTreasuryNeedsTag, xrplSweepPolicies,
			func(f *xrplSweepFixture) { f.node.accountFlags = map[string]uint32{f.treasury.address: 0x00020000} }},
		{"a treasury that requires deposit authorization", sweeps.XRPLTreasuryNeedsAuth, xrplSweepPolicies,
			func(f *xrplSweepFixture) { f.node.accountFlags = map[string]uint32{f.treasury.address: 0x01000000} }},
	} {
		t.Run(refusal.name, func(t *testing.T) {
			f := newXRPLSweepFixtureWithPolicies(t, refusal.policies(t))
			refusal.answer(f)
			ctx := context.Background()
			f.enrol(t)
			if err := f.worker.ReserveNext(ctx); err != nil {
				t.Fatalf("reserve: %v", err)
			}
			if got := f.newestItem(t); got != "skipped/"+refusal.reason {
				t.Fatalf("the item is %q, want skipped/%s", got, refusal.reason)
			}
			if holds, legs, attempts := f.scalar(t, `SELECT count(*) FROM evm_sweep_fee_reservations WHERE blockchain_id = ?`,
				f.blockchainID), f.scalar(t, `SELECT count(*) FROM evm_sweep_leg_executions WHERE blockchain_id = ?`,
				f.blockchainID), f.scalar(t, `SELECT attempt_count FROM evm_sweep_items WHERE id = ?`, f.itemID); holds != 0 ||
				legs != 0 || attempts != 0 || f.broadcaster.calls != 0 {
				t.Fatalf("a refused consolidation held %d fees, made %d legs, spent %d attempts, sent %d times; want none",
					holds, legs, attempts, f.broadcaster.calls)
			}
			if asked := f.node.askedFor[len(f.node.askedFor)-1]; asked != f.treasury.address {
				t.Fatalf("the lane last read %s, want the treasury %s", asked, f.treasury.address)
			}

			// Nothing changed: the next session leaves the wallet out rather than skip it again.
			f.nextSession(t)
			if got := f.newestItem(t); got != "" {
				t.Fatalf("the next session enrolled the held-back wallet as %q", got)
			}

			// The operator fixes the treasury and the hold-back lapses: the wallet is swept.
			f.node.accountErrs, f.node.accountFlags = nil, nil
			f.store.balanceSkipQuietPeriod = time.Millisecond
			f.nextSession(t)
			if got := f.newestItem(t); got != "reserved" {
				t.Fatalf("with the treasury able to receive, the wallet is %q, want reserved", got)
			}
		})
	}
}

// A payment of at least the base reserve creates the treasury account, so an unfunded treasury holds it back not.
func TestAConsolidationThatCreatesTheTreasuryIsSent(t *testing.T) {
	t.Parallel()
	f := newXRPLSweepFixture(t)
	f.node.accountErrs = map[string]error{f.treasury.address: xrplAccountNotFound()}
	f.sweepToBroadcast(t)
	if f.broadcaster.calls != 1 {
		t.Fatalf("the consolidation that creates the treasury was sent %d times, want 1", f.broadcaster.calls)
	}
}

// Exactly the base reserve creates the account; a drop less is tecNO_DST_INSUF_XRP. A read that failed is no answer.
func TestTheBaseReserveIsTheLeastAConsolidationCreatesTheTreasuryWith(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		amount int64
		err    error
		want   string
	}{
		{1_000_000, xrplAccountNotFound(), ""},
		{999_999, xrplAccountNotFound(), sweeps.XRPLTreasuryUnfunded},
		{999_999, nil, ""},
	} {
		if got, err := sweeps.XRPLTreasuryRefusal(0, c.err, c.amount, 1_000_000); err != nil || got != c.want {
			t.Fatalf("%d drops, read error %v: refusal %q (%v), want %q", c.amount, c.err, got, err, c.want)
		}
	}
	unanswered := &XRPLSweepRPCError{cause: context.DeadlineExceeded}
	if got, err := sweeps.XRPLTreasuryRefusal(0, unanswered, 1, 1_000_000); err != unanswered || got != "" {
		t.Fatalf("an unanswered read: refusal %q (%v), want the read's error", got, err)
	}
}

// The flags reach the refusal from rippled's own answer, through the production node readers.
func TestTheProductionXRPLNodeReadsTheTreasurysFlags(t *testing.T) {
	t.Parallel()
	const treasury = "rf1BiGeXwwQoi8Z2ueFYTEXSwuJYfV2Jpn"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch {
		case strings.Contains(string(body), `"account_info"`):
			// 131072 is lsfRequireDestTag.
			_, _ = io.WriteString(w, `{"result":{"account_data":{"Account":"`+treasury+`","Balance":"25000000",`+
				`"Flags":131072,"OwnerCount":0,"Sequence":7},"ledger_index":950,"validated":true,"status":"success"}}`)
		case strings.Contains(string(body), `"server_state"`):
			_, _ = io.WriteString(w, `{"result":{"state":{"validated_ledger":{"base_fee":10,"reserve_base":1000000,`+
				`"reserve_inc":200000}},"status":"success"}}`)
		default:
			http.Error(w, "unexpected method", http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)
	rpc, err := xrploutbound.NewNodeRPC(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	reading, err := (&XRPLSweepNode{account: rpc}).AccountAtValidatedLedger(context.Background(), treasury)
	if err != nil {
		t.Fatalf("read the treasury: %v", err)
	}
	if got, err := sweeps.XRPLTreasuryRefusal(reading.Flags, nil, 5_000_000, reading.ReserveBaseDrops); err != nil ||
		got != sweeps.XRPLTreasuryNeedsTag {
		t.Fatalf("flags %#x: refusal %q (%v), want %s", reading.Flags, got, err, sweeps.XRPLTreasuryNeedsTag)
	}
}

// What ingestion writes for a failed (tec) inclusion, at its own block: the fee event, the effect owned by the
// deposit wallet as the canonical writer owns it, and the posting only.
func (f *xrplSweepFixture) writeFailedInclusion(t *testing.T, txHash string, position int64, fill, parent string) {
	t.Helper()
	c := f.core()
	blockHash := c.seed.blockHash(t, fill)
	blockID := uuid.New()
	testutil.MustExec(t, c.db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, now(), 'canonical', 'finalized', now(), now())`,
		blockID, c.blockchainID, position, blockHash, c.seed.blockHash(t, parent))
	var required, version int
	if err := c.db.Raw(`
		SELECT policy.required_confirmation_count, policy.version
		  FROM confirmation_policy_heads AS head
		  JOIN confirmation_policies AS policy ON policy.id = head.policy_id
		 WHERE head.blockchain_id = ?`, c.blockchainID).Row().Scan(&required, &version); err != nil {
		t.Fatalf("load the confirmation policy: %v", err)
	}
	fee := decimal.NewFromInt(xrplSweepFeeDrops).Shift(-int32(c.seed.nativeDecimals)).String()
	txID, eventID, effectID := uuid.New(), uuid.New(), uuid.New()
	testutil.MustExec(t, c.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, succeeded, sender_address, fee, raw_fee,
			effective_policy_id, effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, 'confirmed', false, ?, ?::numeric, ?, ?, ?,
			'count', ?, ?, 0, 100, now(), now(), false, now(), now())`,
		txID, c.blockchainID, txHash, blockID, position, blockHash,
		c.seed.depositAddress, fee, fee, c.policyID, version, required, required)
	testutil.MustExec(t, c.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash,
			chain_transaction_id, event_key, tx_id, event_kind, source, status,
			finality, allowlist_revision, event_time, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'node',
			'canonical', 'finalized', 1, now(), now(), now())`,
		eventID, c.blockchainID, blockID, position, blockHash, txID,
		c.seed.keyPrefix+":"+txHash+":fee", txHash, c.seed.feeEventKind)
	testutil.WithTriggersDisabled(t, c.db, "chain_effects", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO chain_effects (
				id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
				wallet_id, address, amount, raw_amount, kind, created_at
			) VALUES (?, ?, ?, ?, 0, ?, ?, ?, (-?::numeric), ?, 'fee', now())`,
			effectID, c.blockchainID, eventID, "payer:"+c.seed.depositAddress, c.nativeAsset,
			c.depositRowID, c.seed.depositAddress, fee, "-"+fee)
	})
	testutil.MustExec(t, c.db, `
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, blockchain_id, chain_asset_id,
			direction, amount, raw_amount, role, source_type, chain_effect_id,
			created_by, effective_at, created_at
		) VALUES (?, ?, ?, ?, 'debit', ?::numeric, ?, 'network_fee',
			'chain_effect', ?, ?, now(), now())`,
		uuid.New(), c.accountID, c.blockchainID, c.nativeAsset, fee, fee, effectID, c.seed.owner)
}

// The chain failed the sweep (tec) and burned its fee: the next session must not send it again into the same failure.
func TestAConsolidationTheChainFailedHoldsItsWalletBack(t *testing.T) {
	t.Parallel()
	f := newXRPLSweepFixture(t)
	first := f.sweepToBroadcast(t)
	f.writeFailedInclusion(t, first, 42, "5b", "5c")
	if err := f.worker.SettleNext(context.Background()); err != nil {
		t.Fatalf("settle the failed inclusion: %v", err)
	}
	if got := f.text(t, `SELECT status || '/' || COALESCE(attention_reason_code, '') FROM evm_sweep_leg_executions
		WHERE blockchain_id = ?`, f.blockchainID); got != "operator_attention/"+sweepExecutionFailedReason {
		t.Fatalf("setup: the failed leg is %s", got)
	}

	f.advanceChain(t, 100)
	f.nextSession(t)
	if got := f.newestItem(t); got != "" {
		t.Fatalf("the session after a failed inclusion enrolled the same wallet as %q", got)
	}
	if signed := f.scalar(t, `SELECT count(*) FROM evm_sweep_signed_transaction_intents WHERE blockchain_id = ?`,
		f.blockchainID); signed != 1 {
		t.Fatalf("%d consolidations signed, want only the one that failed", signed)
	}

	// A new deposit moves the wallet: it is planned again.
	f.creditDeposit(t, f.nativeAsset, "40")
	f.node.reading.BalanceDrops = xrplSweepNodeDrops + 40_000_000
	f.node.reading.Sequence = xrplSweepAccountSequence + 1
	f.node.reading.ValidatedLedger = xrplSweepValidatedLedger + 100
	f.nextSession(t)
	if got := f.newestItem(t); got != "reserved" {
		t.Fatalf("after a new deposit the wallet is %q, want reserved", got)
	}
}
