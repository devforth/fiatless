package tronoutbound

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"fiatless/internal/outbound"
	api "fiatless/pkg/proto/tron/api"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// The first head read fails, so the first claim is released and the payout signs at generation 2.
type onceFailingNowBlock struct {
	*treasuryNode
	failed bool
}

func (n *onceFailingNowBlock) NowBlock(ctx context.Context) (*api.BlockExtention, error) {
	if !n.failed {
		n.failed = true
		return nil, errors.New("rpc error: code = Unavailable")
	}
	return n.treasuryNode.NowBlock(ctx)
}

const injectedRefusal = "the ledger refuses this settlement"

// The ledger refuses every settlement posting of withdrawalID, at the statement or at COMMIT.
func refuseSettlementPostings(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID, atCommit bool) {
	t.Helper()
	timing := "NOT DEFERRABLE"
	if atCommit {
		timing = "DEFERRABLE INITIALLY DEFERRED"
	}
	mustExec(t, db, `
		CREATE FUNCTION test_refuse_settlement() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF NEW.withdrawal_id = '`+withdrawalID.String()+`'::uuid THEN
				RAISE EXCEPTION '`+injectedRefusal+`' USING ERRCODE = '23514';
			END IF;
			RETURN NULL;
		END $$`)
	mustExec(t, db, `
		CREATE CONSTRAINT TRIGGER test_refuse_settlement AFTER INSERT ON project_asset_postings
		`+timing+` FOR EACH ROW EXECUTE FUNCTION test_refuse_settlement()`)
}

// A confirmed transaction of ours, charged feeSun, in its own block.
func (f adoptionFixture) landAt(t *testing.T, txHash string, feeSun, position int64, marker string) {
	t.Helper()
	blockHash := "0x" + strings.Repeat(marker, 32)
	blockID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, now(), 'canonical', 'finalized', now(), now())`,
		blockID, f.blockchainID, position, blockHash, "0x"+strings.Repeat("7e", 32))
	var policyID uuid.UUID
	var required, version int
	if err := f.db.Raw(`
		SELECT head.policy_id, policy.required_confirmation_count, policy.version
		  FROM confirmation_policy_heads AS head
		  JOIN confirmation_policies AS policy ON policy.id = head.policy_id
		 WHERE head.blockchain_id = ?`, f.blockchainID).Row().Scan(&policyID, &required, &version); err != nil {
		t.Fatalf("load the confirmation policy head: %v", err)
	}
	txID, eventID := uuid.New(), uuid.New()
	feeDisplay := decimal.NewFromInt(feeSun).Shift(-6).String()
	mustExec(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, succeeded, sender_address, fee, raw_fee,
			effective_policy_id, effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, 'confirmed', true, ?, ?::numeric, ?,
			?, ?, 'count', ?, ?, 0, 100, now(), now(), false, now(), now())`,
		txID, f.blockchainID, txHash, blockID, position, blockHash,
		f.signer.Address(), feeDisplay, strconv.FormatInt(feeSun, 10), policyID,
		version, required, required)
	mustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
			event_key, tx_id, event_kind, source, status, finality, allowlist_revision,
			event_time, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'tron_transaction_fee', 'node', 'canonical',
			'finalized', 1, now(), now(), now())`,
		eventID, f.blockchainID, blockID, position, blockHash, txID, "tron:"+txHash+":fee", txHash)
	mustExec(t, f.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			address, amount, raw_amount, kind
		) VALUES (?, ?, ?, ?, 0, ?, ?, (-?::numeric), ?, 'fee')`,
		uuid.New(), f.blockchainID, eventID, "payer:"+f.signer.Address(),
		f.assetID, f.signer.Address(), feeDisplay, "-"+strconv.FormatInt(feeSun, 10))
}

func (f adoptionFixture) settlementState(t *testing.T, withdrawalID uuid.UUID) string {
	t.Helper()
	return f.text(t, `
		SELECT w.status || '/' || COALESCE(w.last_error, '-')
		    || '/holds=' || (SELECT count(*) FROM withdrawal_reservations r
		                      WHERE r.withdrawal_id = w.id AND r.status = 'active')
		    || '/postings=' || (SELECT count(*) FROM project_asset_postings p WHERE p.withdrawal_id = w.id)
		  FROM withdrawals AS w WHERE w.id = ?`, withdrawalID)
}

// Settlement takes the highest signing generation first. A refused candidate is recorded and set aside,
// so it never comes first again while another payout waits, whichever fence refused it.
func TestARefusedSettlementDoesNotHoldBackThePayoutsBehindIt(t *testing.T) {
	for _, atCommit := range []bool{false, true} {
		t.Run(fmt.Sprintf("refused at commit=%t", atCommit), func(t *testing.T) {
			f := newAdoptionFixture(t)
			token := f.seedTRC20Payout(t)
			f.park(t, f.withdrawalID)
			node := &onceFailingNowBlock{treasuryNode: &treasuryNode{trx: plentySun, tokens: plentySun}}
			f.asRuntime(t, node, func(_ *Store, worker *Worker) {
				if err := worker.ProcessNext(context.Background()); err == nil ||
					!strings.Contains(err.Error(), "Unavailable") {
					t.Fatalf("the first claim = %v, want the head read's error", err)
				}
				mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`,
					token.withdrawalID)
				f.cycle(t, worker, 1)
				mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`,
					f.withdrawalID)
				f.cycle(t, worker, 1)
			})
			generations := f.text(t, `
				SELECT string_agg(signing_generation::text, ',' ORDER BY withdrawal_id = ?)
				  FROM signed_transaction_intents WHERE withdrawal_id IN (?, ?)`,
				f.withdrawalID, token.withdrawalID, f.withdrawalID)
			if generations != "2,1" || node.sent != 2 {
				t.Fatalf("token,trx signing generations = %s after %d sends, want 2,1 after 2: "+
					"the refused payout must be the one settlement takes first", generations, node.sent)
			}
			tokenHash := f.text(t, `SELECT tx_hash FROM signed_transaction_intents WHERE withdrawal_id = ?`,
				token.withdrawalID)
			trxHash := f.text(t, `SELECT tx_hash FROM signed_transaction_intents WHERE withdrawal_id = ?`,
				f.withdrawalID)
			f.landAt(t, tokenHash, 900_000, 42, "5b")
			f.landAt(t, trxHash, 268_000, 43, "6c")
			refuseSettlementPostings(t, f.db, token.withdrawalID, atCommit)

			var passes []error
			f.asRuntime(t, node, func(_ *Store, worker *Worker) {
				for pass := 0; pass < 2; pass++ {
					passes = append(passes, worker.SettleNext(context.Background()))
				}
			})
			if !errors.Is(passes[0], outbound.ErrSettlementRefused) ||
				!strings.Contains(passes[0].Error(), injectedRefusal) ||
				!strings.Contains(passes[0].Error(), token.withdrawalID.String()) {
				t.Fatalf("the first pass = %v, want the token payout's refusal", passes[0])
			}
			if passes[1] != nil {
				t.Fatalf("the second pass = %v, want the TRX payout settled", passes[1])
			}
			if got := f.settlementState(t, f.withdrawalID); got != "confirmed/-/holds=0/postings=2" {
				t.Fatalf("the TRX payout behind the refused one is %s, want confirmed/-/holds=0/postings=2", got)
			}
			if got := f.settlementState(t, token.withdrawalID); got !=
				"broadcast/"+outbound.SettlementRefusedCode+"/holds=2/postings=0" {
				t.Fatalf("the refused payout is %s, want broadcast, recorded as refused, holds intact", got)
			}
		})
	}
}
