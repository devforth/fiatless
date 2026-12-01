package xrploutbound

import (
	"context"
	"strings"
	"testing"
	"time"

	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// C-11: an exchange names its customers by tag on one address, so a transfer pays a restored payout only when it named
// that payout's tag and its destination; a row recorded before the tag was stored pays none on its tag. The payout's
// own signed transaction pays it by its hash whatever the row recorded.
func TestAnXRPLTransferPaysOnlyThePayoutWhoseTagItNamed(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(context.Background(), execution.Lease, f.signer, f.request(7, 1000))
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), prepared, time.Second,
		func(context.Context, string) (SendOutcome, string, error) { return SendAccepted, "rippled-1", nil }); err != nil {
		t.Fatalf("send: %v", err)
	}
	f.observeInclusion(t, prepared.TxHash, prepared.FeeDrops)
	transfer := f.scalar(t, `SELECT id::text FROM chain_transactions WHERE tx_hash = ?`, prepared.TxHash)
	// Restored payouts of the same amount to the same account, which no intent of theirs names.
	restored := map[string]uuid.UUID{}
	for name, tag := range map[string]any{"tag 42": 42, "tag 43": 43, "no tag": nil} {
		restored[name] = uuid.New()
		mustExec(t, f.db, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, allowlist_revision, amount, raw_amount, destination_type,
				destination_address, destination_tag, fee_policy, status, max_attempts, next_attempt_at,
				requested_by, created_at, updated_at, external_id
			) VALUES (?, ?, ?, 1, 12.5, '12.5', 'address', ?, ?, 'normal', 'queued', 10, now(),
				'xrpl-test', now(), now(), gen_random_uuid()::text)`, restored[name], f.blockchainID, f.assetID, destinationAddress, tag)
	}
	paid := func() string {
		var named []string
		for _, name := range []string{"own", "tag 42", "tag 43", "no tag"} {
			payout := f.withdrawalID
			if name != "own" {
				payout = restored[name]
			}
			// As the lane's role: the tag's arm is a function of its own, which needs its grant.
			var movement string
			testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				if err := runtime.Raw(`SELECT withdrawal_transfer_movement(?, ?)`, payout, transfer).
					Row().Scan(&movement); err != nil {
					t.Fatalf("the transfer's movement for %s: %v", name, err)
				}
			})
			named = append(named, name+"="+movement)
		}
		return strings.Join(named, " ")
	}
	for _, c := range []struct {
		name, metadata, recipient, want string
	}{
		{"it named tag 42", `{"destination_tag": 42}`, destinationAddress,
			"own=paid tag 42=paid tag 43=unclear no tag=unclear"},
		{"it named no tag", `{"destination_tag": null}`, destinationAddress,
			"own=paid tag 42=unclear tag 43=unclear no tag=paid"},
		{"it was recorded before the tag was stored", `{}`, destinationAddress,
			"own=paid tag 42=unclear tag 43=unclear no tag=unclear"},
		{"it named another destination", `{"destination_tag": 42}`, treasuryAddress,
			"own=paid tag 42=unclear tag 43=unclear no tag=unclear"},
	} {
		mustExec(t, f.db, `UPDATE chain_transactions SET metadata = ?::jsonb, recipient_address = ? WHERE id = ?`,
			c.metadata, c.recipient, transfer)
		if got := paid(); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}
