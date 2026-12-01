package evmoutbound

import (
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"

	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
)

// A sent transaction as the scanner records it confirmed: its transfer's two legs and its fee as effects, the fee
// posted from its effect when posted (the internal move's settlement waits for that), and returns its id.
func (f *sweepFixture) land(
	t *testing.T, wire []byte, succeeded, posted bool, from, to string, asset uuid.UUID, decimals int32,
) uuid.UUID {
	t.Helper()
	signed, sender := decodeSent(t, wire)
	if strings.ToLower(sender.Hex()) != from {
		t.Fatalf("premise: the transaction leaves %s, not %s", sender.Hex(), from)
	}
	hash := strings.ToLower(signed.Hash().Hex())
	position := f.tip(t) + 1
	f.hashes = confirmPayoutChain(t, f.db, f.blockchainID, 1, position)
	blockHash := strings.ToLower(f.hashes[position].Hex())
	var blockID uuid.UUID
	if err := f.db.Raw(`SELECT id FROM chain_blocks WHERE blockchain_id = ? AND position = ?`,
		f.blockchainID, position).Row().Scan(&blockID); err != nil {
		t.Fatal(err)
	}
	fee := new(big.Int).Mul(new(big.Int).SetUint64(21_000), signed.GasPrice())
	if signed.Type() == types.DynamicFeeTxType {
		fee = new(big.Int).Mul(new(big.Int).SetUint64(21_000), signed.GasFeeCap())
	}
	transactionID := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash,
			state, succeeded, sender_address, recipient_address, fee, raw_fee,
			effective_policy_id, effective_policy_version, confirmation_mode, required_confirmation_count,
			current_confirmation_count, remaining_confirmation_count, progress_percent, required_position,
			processed_position, confirmed_at, confirmation_calculated_at, scanner_stale, created_at, updated_at)
		SELECT ?, ?, ?, ?, ?, ?, 'confirmed', ?, ?, ?, ?::numeric / 1e18, ?,
		       head.policy_id, head.policy_version, 'count', 1, 1, 0, 100, ?, ?, now(), now(), false, now(), now()
		  FROM confirmation_policy_heads AS head WHERE head.blockchain_id = ?`,
		transactionID, f.blockchainID, hash, blockID, position, blockHash, succeeded, from,
		strings.ToLower(signed.To().Hex()), fee.String(), fee.String(), position, position, f.blockchainID)
	event := func(kind, key string) uuid.UUID {
		id := uuid.New()
		testutil.MustExec(t, f.db, `
			INSERT INTO chain_events (
				id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id, event_key, tx_id,
				event_kind, source, status, finality, allowlist_revision, event_time, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'node', 'canonical', 'confirmed', 1, now(), now(), now())`,
			id, f.blockchainID, blockID, position, blockHash, transactionID, "evm:"+hash+":"+key, hash, kind)
		return id
	}
	effect := func(eventID, asset uuid.UUID, key, address, amount, kind string, index int) uuid.UUID {
		id := uuid.New()
		testutil.MustExec(t, f.db, `
			INSERT INTO chain_effects (
				id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?::numeric, ?, ?)`,
			id, f.blockchainID, eventID, key, index, asset, address, amount, amount, kind)
		return id
	}
	if succeeded {
		kind := "evm_native_transfer"
		if asset != f.nativeAssetID {
			kind = "evm_erc20_transfer"
		}
		moved := new(big.Float).Quo(new(big.Float).SetInt(f.transferred(t, signed)),
			new(big.Float).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil))).Text('f', int(decimals))
		transfer := event(kind, "transfer")
		effect(transfer, asset, "from:"+from, from, "-"+moved, "balance_delta", 0)
		effect(transfer, asset, "to:"+to, to, moved, "balance_delta", 1)
	}
	feeText := new(big.Float).Quo(new(big.Float).SetInt(fee), new(big.Float).SetInt(ether("1"))).Text('f', 18)
	feeEffect := effect(event("evm_transaction_fee", "fee"), f.nativeAssetID, "payer:"+from, from, "-"+feeText,
		"fee", 0)
	if posted {
		testutil.MustExec(t, f.db, `
			INSERT INTO project_asset_postings (
				id, project_asset_account_id, blockchain_id, chain_asset_id, direction, amount, raw_amount, role,
				source_type, chain_effect_id, created_by, effective_at, created_at)
			SELECT ?, account.id, account.blockchain_id, account.chain_asset_id, 'debit', ?::numeric, ?,
			       'network_fee', 'chain_effect', ?, 'evm-sweep-test', now(), now()
			  FROM project_asset_accounts AS account WHERE account.blockchain_id = ? AND account.chain_asset_id = ?`,
			uuid.New(), feeText, feeText, feeEffect, f.blockchainID, f.nativeAssetID)
	}
	return transactionID
}

// The transfer's amount: the value of a native one, the uint256 a token transfer moves.
func (f *sweepFixture) transferred(t *testing.T, signed *types.Transaction) *big.Int {
	t.Helper()
	if len(signed.Data()) == 4+32+32 {
		return new(big.Int).SetBytes(signed.Data()[4+32:])
	}
	return signed.Value()
}

func (f *sweepFixture) tip(t *testing.T) int64 {
	t.Helper()
	var tip int64
	if err := f.db.Raw(`SELECT next_position - 1 FROM chain_sync_checkpoints
		WHERE blockchain_id = ? AND stream = 'live:evm:canonical:v1'`, f.blockchainID).Scan(&tip).Error; err != nil {
		t.Fatal(err)
	}
	return tip
}

func (f *sweepFixture) settle(t *testing.T) CanonicalSettlementResult {
	t.Helper()
	result, err := f.store.processNextCanonicalWithdrawalAllNetworks(t.Context(), "evm-sweep-settlement")
	if err != nil {
		t.Fatalf("settle: %v", err)
	}
	return result
}

// The ledger rows a withdrawal left: its settlement postings, its holds by status and release, and its role.
func (f *sweepFixture) ledgerTrail(t *testing.T, withdrawalID, transactionID uuid.UUID) string {
	t.Helper()
	var trail string
	if err := f.db.Raw(`
		SELECT (SELECT count(*) FROM project_asset_postings WHERE withdrawal_id = ?) || '/' ||
		       COALESCE((SELECT string_agg(purpose || ':' || status || ':' || COALESCE(release_reason_code, '-'), ','
		                                   ORDER BY purpose)
		                   FROM withdrawal_reservations WHERE withdrawal_id = ?), '-') || '/' ||
		       COALESCE((SELECT string_agg(role, ',' ORDER BY role) FROM project_chain_transaction_roles
		                  WHERE chain_transaction_id = ?), '-')`,
		withdrawalID, withdrawalID, transactionID).Scan(&trail).Error; err != nil {
		t.Fatal(err)
	}
	return trail
}

// A sweep posts nothing at settlement: its legs and fee post from chain effects. It waits, linked and named as a
// sweep, while its fee is unposted, then releases its one hold; a failed one ends failed the same way.
func TestASweepSettlesWithoutAPostingOnceItsFeeIsPosted(t *testing.T) {
	t.Parallel()
	for _, succeeded := range []bool{true, false} {
		t.Run(fmt.Sprintf("succeeded=%t", succeeded), func(t *testing.T) {
			f := seedSweepFixture(t)
			source := f.source(t, 9)
			sweepID := f.sweep(t, f.db, source, f.nativeAssetID, "1", roomyFee, nil)
			node := sweepNode(ether("2"), nil)
			f.asSweeper(t, node, func(worker *Worker) { cycle(t, worker, 1) })
			transactionID := f.land(t, node.sent[0], succeeded, false, source.lower(),
				strings.ToLower(f.treasury), f.nativeAssetID, 18)

			if result := f.settle(t); result.Settled || !result.Linked {
				t.Fatalf("an unposted fee settled the sweep: %+v", result)
			}
			if trail := f.ledgerTrail(t, sweepID, transactionID); trail != "0/network_fee:active:-/sweep" {
				t.Fatalf("the waiting sweep left %s, want its hold active and its sweep role", trail)
			}
			if result, err := f.store.processNextCanonicalWithdrawalAllNetworks(t.Context(), "evm-sweep-settlement"); !errors.Is(err, ErrNoCanonicalWithdrawal) {
				t.Fatalf("a sweep waiting for its fee's posting headed the queue again: %+v %v", result, err)
			}
			testutil.MustExec(t, f.db, `
				INSERT INTO project_asset_postings (
					id, project_asset_account_id, blockchain_id, chain_asset_id, direction, amount, raw_amount, role,
					source_type, chain_effect_id, created_by, effective_at, created_at)
				SELECT gen_random_uuid(), account.id, account.blockchain_id, account.chain_asset_id, 'debit',
				       abs(effect.amount), abs(effect.amount)::text, 'network_fee', 'chain_effect', effect.id,
				       'evm-sweep-test', now(), now()
				  FROM chain_effects AS effect
				  JOIN chain_events AS event ON event.id = effect.event_id
				  JOIN project_asset_accounts AS account
				    ON account.blockchain_id = effect.blockchain_id AND account.chain_asset_id = effect.chain_asset_id
				 WHERE event.chain_transaction_id = ? AND effect.kind = 'fee'`, transactionID)

			want := "confirmed"
			if !succeeded {
				want = "failed"
			}
			if result := f.settle(t); !result.Settled || string(result.Status) != want {
				t.Fatalf("the sweep settled %+v, want %s", result, want)
			}
			if trail := f.ledgerTrail(t, sweepID, transactionID); trail !=
				"0/network_fee:released:posted_from_chain_effects/sweep" {
				t.Fatalf("the settled sweep left %s, want no posting and its hold released", trail)
			}
			var allocation string
			if err := f.db.Raw(`SELECT status FROM evm_nonce_allocations WHERE withdrawal_id = ?`, sweepID).
				Scan(&allocation).Error; err != nil || allocation != "confirmed" {
				t.Fatalf("the sweep's nonce is %q (%v), want confirmed", allocation, err)
			}
		})
	}
}
