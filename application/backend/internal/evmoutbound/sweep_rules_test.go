package evmoutbound

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/quarantine"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
)

// A source that no longer holds the amount and the fee ceiling the planner fixed ends the sweep
// stale before any claim, unsigned and uncharged, so the planner plans the address again; at exactly enough it signs.
func TestASweepItsSourceCannotPayEndsStaleUnclaimed(t *testing.T) {
	t.Parallel()
	amount, maxFee := ether("1"), big.NewInt(1_000_000_000_000_000)
	for name, tc := range map[string]struct {
		token          bool
		native, tokens *big.Int
		want           string
	}{
		"native one wei short": {native: new(big.Int).Sub(new(big.Int).Add(amount, maxFee), big.NewInt(1)),
			want: "failed/0/sweep_stale/0/0/sweep_stale"},
		"native exactly enough": {native: new(big.Int).Add(amount, maxFee), want: "broadcast/1/-/1/1/-"},
		"token one unit short": {token: true, native: ether("1"), tokens: big.NewInt(99_999_999),
			want: "failed/0/sweep_stale/0/0/sweep_stale"},
		"token without the fee ceiling in native": {token: true, tokens: big.NewInt(100_000_000),
			native: new(big.Int).Sub(maxFee, big.NewInt(1)), want: "failed/0/sweep_stale/0/0/sweep_stale"},
		"token exactly enough": {token: true, tokens: big.NewInt(100_000_000), native: maxFee,
			want: "broadcast/1/-/1/1/-"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := seedSweepFixture(t)
			source := f.source(t, 5)
			asset, units := f.nativeAssetID, "1"
			if tc.token {
				asset, units = f.tokenAssetID, "100"
			}
			sweepID := f.sweep(t, f.db, source, asset, units, maxFee.String(), nil)
			node := sweepNode(tc.native, tc.tokens)
			f.asSweeper(t, node, func(worker *Worker) { cycle(t, worker, 1) })
			if state := sweepState(t, f.db, sweepID); state != tc.want {
				t.Fatalf("the sweep is %s, want %s", state, tc.want)
			}
		})
	}
}

// At signing the fee is priced at the head under the sweep's ceiling. A token sweep waits a spike
// out, its attempt refunded, since its gas is already at the address; a native sweep's amount was fixed under the old
// fee, so it ends stale, unsigned and uncharged, and is planned again.
func TestAFeeSpikePastASweepsCeilingDefersATokenAndEndsANative(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		token   bool
		ceiling int64
		want    string
	}{
		"token one wei past": {token: true, ceiling: tokenTransferFee - 1,
			want: "queued/0/network_fee_above_limit/0/0/-"},
		"token at its ceiling":  {token: true, ceiling: tokenTransferFee, want: "broadcast/1/-/1/1/-"},
		"native one wei past":   {ceiling: nativeTransferFee - 1, want: "failed/1/sweep_stale/0/0/sweep_stale"},
		"native at its ceiling": {ceiling: nativeTransferFee, want: "broadcast/1/-/1/1/-"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := seedSweepFixture(t)
			source := f.source(t, 6)
			asset, units := f.nativeAssetID, "1"
			if tc.token {
				asset, units = f.tokenAssetID, "100"
			}
			sweepID := f.sweep(t, f.db, source, asset, units, big.NewInt(tc.ceiling).String(), nil)
			node := sweepNode(ether("2"), big.NewInt(1_000_000_000))
			f.asSweeper(t, node, func(worker *Worker) { cycle(t, worker, 1) })
			if state := sweepState(t, f.db, sweepID); state != tc.want {
				t.Fatalf("the sweep is %s with %d sent, want %s", state, len(node.sent), tc.want)
			}
		})
	}
}

// A queued sweep priced over one of its network's fee limits at the head waits under the limit's own reason, not the
// node's, its attempt refunded.
func TestASweepOverItsNetworksFeeLimitsWaitsUnderTheirReason(t *testing.T) {
	t.Parallel()
	for name, lower := range map[string]func(*NetworkPolicy){
		"gas limit":   func(policy *NetworkPolicy) { policy.MaximumGasLimit = 25_199 },
		"total fee":   func(policy *NetworkPolicy) { policy.MaximumTotalFeeAtomic = big.NewInt(nativeTransferFee - 1) },
		"fee per gas": func(policy *NetworkPolicy) { policy.MaximumFeePerGasAtomic = big.NewInt(1_249_999_999) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := seedSweepFixture(t)
			sweepID := f.sweep(t, f.db, f.source(t, 6), f.nativeAssetID, "1", roomyFee, nil)
			node := sweepNode(ether("2"), nil)
			f.asSweeper(t, node, func(worker *Worker) {
				network := worker.networks[f.blockchainID]
				lower(&network.Policy)
				worker.networks[f.blockchainID] = network
				cycle(t, worker, 1)
			})
			if state := sweepState(t, f.db, sweepID); state != "queued/0/network_fee_above_limit/0/0/-" || len(node.sent) != 0 {
				t.Fatalf("the sweep is %s with %d sent, want queued/0/network_fee_above_limit/0/0/- with none", state,
					len(node.sent))
			}
		})
	}
}

// A deposit address's first sweep signs only once its nonce at the confirmed block is its pending one, never
// on the treasury's fail-open path: unread, or under a pending answer an outside transaction raised, it waits
// unclaimed and named.
func TestAFreshDepositSignsOnlyAtTheNonceItsConfirmedBlockShows(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	source := f.source(t, 8)
	sweepID := f.sweep(t, f.db, source, f.nativeAssetID, "1", roomyFee, nil)
	node := sweepNode(ether("2"), nil)
	tick := func() {
		t.Helper()
		f.asSweeper(t, node, func(worker *Worker) {
			worker.retryDelay = 0
			cycle(t, worker, 1)
		})
	}
	node.nonceErr = errors.New("missing trie node")
	tick()
	if state := sweepState(t, f.db, sweepID); state != "queued/0/deposit_nonce_unproven/0/0/-" || len(node.sent) != 0 {
		t.Fatalf("with its confirmed nonce unread the sweep is %s, %d sent; want it waiting unclaimed", state,
			len(node.sent))
	}
	node.nonceErr, node.nonce = nil, 1
	tick()
	if state := sweepState(t, f.db, sweepID); state != "queued/0/deposit_nonce_unproven/0/0/-" || len(node.sent) != 0 {
		t.Fatalf("under an outside pending transaction the sweep is %s, %d sent; want it waiting unclaimed", state,
			len(node.sent))
	}
	node.nonce = 0
	tick()
	if state := sweepState(t, f.db, sweepID); !strings.HasPrefix(state, "broadcast/1/") || len(node.sent) != 1 {
		t.Fatalf("with both answers at 0 the sweep is %s, %d sent; want it broadcast", state, len(node.sent))
	}
	if signed, _ := decodeSent(t, node.sent[0]); signed.Nonce() != 0 {
		t.Fatalf("the first sweep signed at %d, want 0", signed.Nonce())
	}
}

// A sweep never records or lifts the treasury's refusal of a token. A token the treasury cannot send is
// not swept in at all; and a deposit's passing simulation leaves a refusal recorded before the claim in place.
func TestASweepNeverClearsTheTreasurysRefusal(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	source := f.source(t, 12)
	sweepID := f.sweep(t, f.db, source, f.tokenAssetID, "100", roomyFee, nil)
	node := sweepNode(ether("1"), big.NewInt(1_000_000_000))
	if err := treasurycustody.RecordTransferRefusal(t.Context(), f.db, f.blockchainID, f.tokenAssetID); err != nil {
		t.Fatal(err)
	}
	f.asSweeper(t, node, func(worker *Worker) { cycle(t, worker, 1) })
	if state := sweepState(t, f.db, sweepID); state != "queued/0/-/0/0/-" || len(node.sent) != 0 {
		t.Fatalf("a token the treasury cannot send was swept: %s, %d sent", state, len(node.sent))
	}

	testutil.MustExec(t, f.db, `DELETE FROM treasury_transfer_refusals WHERE chain_asset_id = ?`, f.tokenAssetID)
	// Recorded while the sweep is priced, dated before its claim: the treasury's own lift would take it.
	node.refuse = func(ethereum.CallMsg) error {
		testutil.MustExec(t, f.db, `
			INSERT INTO treasury_transfer_refusals (blockchain_id, chain_asset_id, refused_at)
			VALUES (?, ?, clock_timestamp() - INTERVAL '1 hour') ON CONFLICT DO NOTHING`, f.blockchainID, f.tokenAssetID)
		return nil
	}
	f.asSweeper(t, node, func(worker *Worker) { cycle(t, worker, 1) })
	if state := sweepState(t, f.db, sweepID); !strings.HasPrefix(state, "broadcast/1/") {
		t.Fatalf("premise: the sweep's simulation passed and it was sent, got %s", state)
	}
	var refusals int64
	if err := f.db.Raw(`SELECT count(*) FROM treasury_transfer_refusals WHERE blockchain_id = ? AND chain_asset_id = ?`,
		f.blockchainID, f.tokenAssetID).Scan(&refusals).Error; err != nil || refusals != 1 {
		t.Fatalf("the sweep's passing simulation lifted the treasury's refusal: %d rows (%v)", refusals, err)
	}
}

// A token that refuses the deposit's own transfer at one canonical head (a freeze of the deposit, a pause) ends the
// sweep unsigned in a verdict of its own; nothing is recorded against the treasury, whose payouts go on.
func TestATokenRefusingTheDepositEndsTheSweepInAVerdict(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	source := f.source(t, 13)
	sweepID := f.sweep(t, f.db, source, f.tokenAssetID, "100", roomyFee, nil)
	node := sweepNode(ether("1"), big.NewInt(1_000_000_000))
	node.estimateErr = rpcAnswer{code: 3, message: "execution reverted: Blacklistable: account is blacklisted"}
	node.callErr = node.estimateErr
	f.asSweeper(t, node, func(worker *Worker) { cycle(t, worker, 1) })
	if state := sweepState(t, f.db, sweepID); state != "failed/1/token_refused/0/0/token_refused" {
		t.Fatalf("the refused sweep is %s, want it failed unsigned as token_refused", state)
	}
	var verdict string
	if err := f.db.Raw(`SELECT verdict FROM sweep_verdicts WHERE deposit_wallet_id = ? AND chain_asset_id = ?`,
		source.walletID, f.tokenAssetID).Scan(&verdict).Error; err != nil || verdict != "token_refused" {
		t.Fatalf("the wallet's verdict is %q (%v), want token_refused", verdict, err)
	}
	var refusals int64
	if err := f.db.Raw(`SELECT count(*) FROM treasury_transfer_refusals WHERE blockchain_id = ?`, f.blockchainID).
		Scan(&refusals).Error; err != nil || refusals != 0 {
		t.Fatalf("a deposit's refusal was recorded against the treasury: %d rows (%v)", refusals, err)
	}
}

// A deposit key whose recorded path derives another address signs nothing: the sweep ends unsigned and the wallet's
// asset is set aside at once.
func TestADepositKeyThatDerivesAnotherAddressEndsTheSweep(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	source := f.source(t, 14)
	testutil.MustExec(t, f.db, `UPDATE wallets SET derivation_path = ? WHERE id = ?`, "m/44'/60'/0'/0/15",
		source.walletID)
	sweepID := f.sweep(t, f.db, source, f.nativeAssetID, "1", roomyFee, nil)
	node := sweepNode(ether("2"), nil)
	f.asSweeper(t, node, func(worker *Worker) { cycle(t, worker, 1) })
	if state := sweepState(t, f.db, sweepID); state != "failed/1/deposit_key_mismatch/0/0/deposit_key_mismatch" ||
		len(node.sent) != 0 {
		t.Fatalf("the mismatched key's sweep is %s with %d sent, want it failed unsigned", state, len(node.sent))
	}
	// The planner clears a counting run each time it plans the wallet again, so only a set-aside outlasts it.
	if err := quarantine.Clear(f.db, quarantine.SweepItem, &f.nativeAssetID, source.walletID); err != nil {
		t.Fatal(err)
	}
	var counted string
	if err := f.db.Raw(`SELECT failure_code || '/' || consecutive_failures || '/' ||
		CASE WHEN quarantined_at IS NULL THEN 'counting' ELSE 'operator_attention' END FROM lane_item_quarantine
		WHERE lane = 'sweep_item' AND item_id = ? AND chain_asset_id = ?`, source.walletID, f.nativeAssetID).
		Scan(&counted).Error; err != nil || counted != "deposit_key_mismatch/1/operator_attention" {
		t.Fatalf("the wallet's asset is %q (%v), want set aside at once for deposit_key_mismatch", counted, err)
	}
}

// A deposit address's kept answer holds its sweep, and a node hangs on the newer confirmed block: the sweep still waits
// for its next attempt instead of being read again on every tick.
func TestAHeldSweepMovesItsNextAttemptWhileTheNodeHangs(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	sweepID := f.sweep(t, f.db, f.source(t, 47), f.nativeAssetID, "1", roomyFee, nil)
	node := sweepNode(ether("2"), nil)
	node.canonicalNonce = 1
	due := func() (due bool) {
		t.Helper()
		if err := f.db.Raw(`SELECT next_attempt_at <= clock_timestamp() FROM withdrawals WHERE id = ?`, sweepID).
			Row().Scan(&due); err != nil {
			t.Fatal(err)
		}
		return due
	}
	tick := func(node NodeRPC) {
		t.Helper()
		f.asSweeper(t, node, func(worker *Worker) {
			worker.observationTimeout, worker.retryDelay = 250*time.Millisecond, time.Hour
			cycle(t, worker, 1)
		})
		if state := sweepState(t, f.db, sweepID); state != "queued/0/deposit_nonce_unproven/0/0/-" || due() {
			t.Fatalf("the sweep is %s, due %t; want it held until its next attempt", state, due())
		}
	}
	tick(node)
	hashes := confirmPayoutChain(t, f.db, f.blockchainID, 1, proofTip+1)
	testutil.MustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`, sweepID)
	tick(&hangingStateNode{fakeOutboundNode: node, hang: hashes[proofTip+1]})
}

// A node that cannot read one address's balance.
type unreadSourceNode struct {
	*fakeOutboundNode
	unread common.Address
}

var errUpstreamTimeout = errors.New("upstream timeout")

func (n unreadSourceNode) BalanceAtCanonicalHash(
	ctx context.Context, account common.Address, block common.Hash,
) (*big.Int, error) {
	if account == n.unread {
		return nil, errUpstreamTimeout
	}
	return n.fakeOutboundNode.BalanceAtCanonicalHash(ctx, account, block)
}

// The claim takes only a sweep whose source this tick read: one the node could not read waits unclaimed, even ahead
// of a readable one, and its attempt is not spent.
func TestASweepWhoseSourceWentUnreadIsNotClaimed(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	unread, readable := f.source(t, 45), f.source(t, 46)
	unreadID := f.sweep(t, f.db, unread, f.nativeAssetID, "1", roomyFee, nil)
	readableID := f.sweep(t, f.db, readable, f.nativeAssetID, "1", roomyFee, nil)
	testutil.MustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = next_attempt_at - INTERVAL '1 minute'
		WHERE id = ?`, unreadID)
	node := unreadSourceNode{fakeOutboundNode: sweepNode(ether("2"), nil),
		unread: common.HexToAddress(unread.address)}
	f.asSweeper(t, node, func(worker *Worker) {
		if err := worker.ProcessNext(t.Context()); !errors.Is(err, errUpstreamTimeout) {
			t.Fatalf("the unread source was reported as %v, want the node's own error", err)
		}
	})
	if state := sweepState(t, f.db, unreadID); state != "queued/0/-/0/0/-" {
		t.Fatalf("the unread source's sweep is %s, want it waiting unclaimed", state)
	}
	if state := sweepState(t, f.db, readableID); !strings.HasPrefix(state, "broadcast/1/") {
		t.Fatalf("the readable source's sweep is %s, want it sent", state)
	}
}

// The treasury admits one transaction until it confirms, so a due payout goes before an older gas top-up.
func TestADuePayoutGoesBeforeAnOlderGasTopUp(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	source := f.source(t, 16)
	topUpID, _ := f.toppedUpSweep(t, source, "0.001", "100", roomyFee)
	payoutID := createPreparationWithdrawal(t, f.preparationFixture, f.nativeAssetID, "1")
	node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000)}
	asRuntime(t, f.preparationFixture, map[uuid.UUID]NodeRPC{f.blockchainID: node}, func(worker *Worker) {
		cycle(t, worker, 1)
	})
	if state := payoutState(t, f.preparationFixture, payoutID); !strings.HasPrefix(state, "broadcast/1/") {
		t.Fatalf("the payout is %s, want it ahead of the older top-up", state)
	}
	if state := sweepState(t, f.db, topUpID); state != "queued/0/-/0/0/-" {
		t.Fatalf("the top-up is %s, want it behind the payout", state)
	}
	if _, sender := decodeSent(t, node.sent[0]); sender != common.HexToAddress(f.treasury) {
		t.Fatalf("the payout left %s, want the treasury", sender.Hex())
	}
}
